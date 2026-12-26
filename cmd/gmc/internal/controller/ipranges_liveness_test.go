package controller

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/actions-gateway/github-actions-gateway/githubapp/heartbeat"
	"github.com/actions-gateway/github-actions-gateway/githubapp/httpx"
)

type blockingFetcher struct{ entered chan struct{} }

func (f *blockingFetcher) FetchIPRanges(ctx context.Context) (GitHubMeta, error) {
	close(f.entered)
	<-ctx.Done()
	return GitHubMeta{}, ctx.Err()
}

// startIPRangesWithLiveness starts r on a Monitor clock offset ahead of a fixed start.
// reads counts the loop's readings of that clock, one per stamp.
func startIPRangesWithLiveness(t *testing.T, r *IPRangeReconciler) (m *heartbeat.Monitor, offset, reads *atomic.Int64) {
	t.Helper()
	offset, reads = &atomic.Int64{}, &atomic.Int64{}
	start := time.Unix(1_000_000, 0)
	m = &heartbeat.Monitor{Now: func() time.Time {
		reads.Add(1)
		return start.Add(time.Duration(offset.Load()))
	}}
	r.Client = fake.NewClientBuilder().WithScheme(newIPRangeScheme(t)).Build()
	r.Cache = &IPRangeCache{}
	r.Liveness = m
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = r.Start(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	return m, offset, reads
}

func TestIPRangeReconciler_Liveness(t *testing.T) {
	t.Run("a wedged refresh fails", func(t *testing.T) {
		f := &blockingFetcher{entered: make(chan struct{})}
		m, offset, _ := startIPRangesWithLiveness(t, &IPRangeReconciler{Fetcher: f})
		<-f.entered
		offset.Store(int64(heartbeat.DefaultBound + time.Second))
		require.ErrorContains(t, m.Check(nil), "GitHub IP-range refresh")
	})
	t.Run("the day between refreshes is live", func(t *testing.T) {
		f := &scriptedFetcher{cidrs: []net.IPNet{parseCIDR(t, "140.82.112.0/20")}}
		m, offset, reads := startIPRangesWithLiveness(t, &IPRangeReconciler{Fetcher: f, Interval: 24 * time.Hour})
		// Registration, the fetch, then the wait for the next tick.
		require.Eventually(t, func() bool { return reads.Load() == 3 }, 20*time.Second, time.Millisecond)
		offset.Store(int64(24 * time.Hour))
		require.NoError(t, m.Check(nil))
	})
	t.Run("an hour-long rate limit is live", func(t *testing.T) {
		f := &scriptedFetcher{errs: []error{&httpx.RateLimitError{RetryAfter: time.Hour}}}
		waiting := make(chan struct{})
		m, offset, _ := startIPRangesWithLiveness(t, &IPRangeReconciler{Fetcher: f, after: func(time.Duration) <-chan time.Time {
			close(waiting)
			return nil
		}})
		<-waiting
		offset.Store(int64(time.Hour))
		require.NoError(t, m.Check(nil))
	})
}
