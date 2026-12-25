package token_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/actions-gateway/github-actions-gateway/agc/internal/token"
	"github.com/actions-gateway/github-actions-gateway/githubapp"
	"github.com/actions-gateway/github-actions-gateway/githubapp/heartbeat"
)

type blockingProvider struct {
	stubProvider
	entered chan struct{}
}

func (p *blockingProvider) TokenWithExpiry(ctx context.Context) (*githubapp.InstallationToken, error) {
	close(p.entered)
	<-ctx.Done()
	return nil, ctx.Err()
}

func startWithLiveness(t *testing.T, provider githubapp.ExpiringTokenProvider) (*heartbeat.Monitor, *atomic.Int64, *fakeClock) {
	t.Helper()
	offset := &atomic.Int64{}
	m := &heartbeat.Monitor{Now: func() time.Time { return epoch.Add(time.Duration(offset.Load())) }}
	clock := newFakeClock(epoch)
	mgr := token.NewManager(provider, clock)
	mgr.Liveness = m
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); clock.Stop() })
	mgr.Start(ctx)
	return m, offset, clock
}

func TestLiveness_WedgedFetchFails(t *testing.T) {
	p := &blockingProvider{entered: make(chan struct{})}
	m, offset, _ := startWithLiveness(t, p)
	<-p.entered

	offset.Store(int64(heartbeat.DefaultBound + time.Second))
	require.ErrorContains(t, m.Check(nil), "installation token refresh")
}

func TestLiveness_SleepUntilRefreshIsLive(t *testing.T) {
	p := &stubProvider{tokens: []*githubapp.InstallationToken{{Token: "t", ExpiresAt: epoch.Add(time.Hour)}}}
	m, offset, clock := startWithLiveness(t, p)
	require.Eventually(t, func() bool { return clock.Waiters() == 1 }, 20*time.Second, time.Millisecond)

	offset.Store(int64(55 * time.Minute))
	require.NoError(t, m.Check(nil))
}

type rejectingProvider struct {
	stubProvider
	attempts atomic.Int64
}

func (p *rejectingProvider) TokenWithExpiry(context.Context) (*githubapp.InstallationToken, error) {
	p.attempts.Add(1)
	return nil, errors.New("401 bad credentials")
}

func TestLiveness_RejectedCredentialIsLive(t *testing.T) {
	p := &rejectingProvider{}
	m, offset, clock := startWithLiveness(t, p)
	for range 10 {
		before := p.attempts.Load()
		offset.Add(int64(heartbeat.DefaultBound / 3))
		require.NoError(t, m.Check(nil))
		// Two, because the first may have been stamped before the offset moved.
		require.Eventually(t, func() bool {
			clock.Advance(time.Minute)
			return p.attempts.Load() >= before+2
		}, 20*time.Second, time.Millisecond)
	}
}
