package scalesetlistener_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/actions-gateway/github-actions-gateway/agc/internal/scalesetlistener"
	"github.com/actions-gateway/github-actions-gateway/githubapp/heartbeat"
	"github.com/actions-gateway/github-actions-gateway/scaleset"
	"github.com/actions-gateway/github-actions-gateway/scaleset/scalesettest"
)

// livenessClock is a Monitor clock a test moves by hand while the loop runs.
type livenessClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *livenessClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *livenessClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newLiveness() (*heartbeat.Monitor, *livenessClock) {
	c := &livenessClock{now: time.Unix(1_000_000, 0)}
	return &heartbeat.Monitor{Now: c.Now}, c
}

func withLiveness(m *heartbeat.Monitor) func(*scalesetlistener.Config) {
	return func(cfg *scalesetlistener.Config) { cfg.Liveness = m }
}

// pollTripper answers every GetMessage with poll and passes other requests through.
type pollTripper struct {
	poll func() (*http.Response, error)

	mu    sync.Mutex
	polls int
}

func (p *pollTripper) RoundTrip(*http.Request) (*http.Response, error) {
	p.mu.Lock()
	p.polls++
	p.mu.Unlock()
	return p.poll()
}

func (p *pollTripper) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.polls
}

func withPollTripper(t *testing.T, srv *scalesettest.Server, p *pollTripper) func(*scalesetlistener.Config) {
	t.Helper()
	c, err := scaleset.New(scaleset.Config{
		TokenProvider: stubTokenProvider("install-token"),
		ConfigURL:     "https://github.com/acme",
		APIBase:       srv.URL,
		HTTPClient:    srv.HTTPClient(),
		PollClient:    &http.Client{Transport: p},
	})
	require.NoError(t, err)
	return func(cfg *scalesetlistener.Config) { cfg.Client = c }
}

// requireLiveAcrossPolls moves the clock well past the bound in steps shorter than it,
// one per fresh poll, and requires the check to pass throughout.
func requireLiveAcrossPolls(t *testing.T, m *heartbeat.Monitor, clock *livenessClock, polls func() int) {
	t.Helper()
	for range 10 {
		before := polls()
		clock.advance(heartbeat.DefaultBound / 3)
		require.NoError(t, m.Check(nil))
		// Two, because the first may have been stamped before the clock moved.
		require.Eventually(t, func() bool { return polls() >= before+2 }, 20*time.Second, time.Millisecond)
	}
}

func TestLiveness_WedgedLoopFailsAndRecovers(t *testing.T) {
	srv := scalesettest.New()
	t.Cleanup(srv.Close)
	m, clock := newLiveness()
	prov := &gateProvisioner{release: make(chan struct{})}
	_, ssID := startListenerFunc(t, srv, fixedCapacity(1), prov.provision, nil, withLiveness(m))
	t.Cleanup(prov.unblock)

	srv.EnqueueJob(ssID)
	require.Eventually(t, func() bool { return prov.entered() == 1 }, 20*time.Second, time.Millisecond)

	clock.advance(heartbeat.DefaultBound)
	require.NoError(t, m.Check(nil))
	clock.advance(time.Second)
	require.ErrorContains(t, m.Check(nil), "scale-set listener acme/linux")

	prov.unblock()
	require.Eventually(t, func() bool { return m.Check(nil) == nil }, 20*time.Second, time.Millisecond)
}

func TestLiveness_IdleListenerStaysLive(t *testing.T) {
	srv := scalesettest.New()
	t.Cleanup(srv.Close)
	srv.SetPollTimeout(time.Millisecond)
	m, clock := newLiveness()
	// Zero capacity is what a paused set, or one scaled to zero, advertises.
	startListener(t, srv, fixedCapacity(0), &recordingProvisioner{srv: srv}, nil, withLiveness(m))

	requireLiveAcrossPolls(t, m, clock, func() int { return pollCalls(srv) })
}

func TestLiveness_GitHubFailuresStayLive(t *testing.T) {
	status := func(code int) func() (*http.Response, error) {
		return func() (*http.Response, error) {
			return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
	}
	for name, poll := range map[string]func() (*http.Response, error){
		"unreachable":        func() (*http.Response, error) { return nil, errors.New("connection refused") },
		"server error":       status(http.StatusBadGateway),
		"credential expired": status(http.StatusUnauthorized),
		"rate limited":       status(http.StatusTooManyRequests),
	} {
		t.Run(name, func(t *testing.T) {
			srv := scalesettest.New()
			t.Cleanup(srv.Close)
			m, clock := newLiveness()
			tr := &pollTripper{poll: poll}
			startListener(t, srv, fixedCapacity(1), &recordingProvisioner{srv: srv}, nil,
				withLiveness(m), withPollTripper(t, srv, tr))

			requireLiveAcrossPolls(t, m, clock, tr.count)
		})
	}
}

func TestLiveness_LongRetryAfterStaysLive(t *testing.T) {
	srv := scalesettest.New()
	t.Cleanup(srv.Close)
	m, clock := newLiveness()
	tr := &pollTripper{poll: func() (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header:     http.Header{"Retry-After": {"7200"}},
			Body:       io.NopCloser(strings.NewReader("")),
		}, nil
	}}
	limited := make(chan struct{}, 1)
	startListener(t, srv, fixedCapacity(1), &recordingProvisioner{srv: srv}, nil,
		withLiveness(m), withPollTripper(t, srv, tr),
		func(cfg *scalesetlistener.Config) { cfg.PollErrors = signalPollError(limited) })
	<-limited

	// The counter is written before the wait is declared, so let that land first.
	start := clock.Now()
	require.Eventually(t, func() bool {
		clock.mu.Lock()
		clock.now = start.Add(2 * time.Hour)
		clock.mu.Unlock()
		ok := m.Check(nil) == nil
		if !ok {
			clock.mu.Lock()
			clock.now = start
			clock.mu.Unlock()
		}
		return ok
	}, 20*time.Second, time.Millisecond)
	assert.Equal(t, 1, tr.count(), "the loop must still be inside the server's wait")
}

type signalPollError chan struct{}

func (s signalPollError) IncPollError(string) {
	select {
	case s <- struct{}{}:
	default:
	}
}

func TestLiveness_StoppedListenerIsRetired(t *testing.T) {
	srv := scalesettest.New()
	t.Cleanup(srv.Close)
	m, clock := newLiveness()
	l, err := scalesetlistener.New(scalesetlistener.Config{
		Client:       newClient(t, srv),
		ScaleSetName: "linux",
		OwnerName:    "acme/linux",
		Provision:    (&recordingProvisioner{srv: srv}).provision,
		Capacity:     fixedCapacity(1),
		Liveness:     m,
	})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done, err := l.Start(ctx)
	require.NoError(t, err)
	cancel()
	<-done

	clock.advance(24 * time.Hour)
	assert.NoError(t, m.Check(nil))
}
