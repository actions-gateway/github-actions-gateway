package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// abandonedRunAPI fakes one run the way GitHub answers the abandoned arm: in progress with
// its abandoned job queued until a force-cancel concludes it cancelled, and a re-run of
// the cancelled run starting the next attempt. A run in progress refuses a re-run, and a
// later attempt then concludes failed, so a caller that retries past the refusal is
// accepted. reruns counts the accepted ones.
type abandonedRunAPI struct {
	mu           sync.Mutex
	attempt      int
	conclusion   string // empty while the run is in progress
	forceCancels int
	reruns       int
}

func (a *abandonedRunAPI) handle(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	path := r.URL.Path
	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/force-cancel"):
		a.forceCancels++
		a.conclusion = runConclusionCancelled
		w.WriteHeader(http.StatusAccepted)
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/rerun-failed-jobs"):
		if a.conclusion == "" {
			if a.attempt > 1 {
				a.conclusion = "failure"
			}
			http.Error(w, `{"message":"This workflow is already running"}`, http.StatusForbidden)
			return
		}
		a.reruns++
		a.attempt++
		a.conclusion = ""
		w.WriteHeader(http.StatusCreated)
	case r.Method == http.MethodGet && strings.HasSuffix(path, "/jobs"):
		status, conclusion := "queued", ""
		if a.conclusion != "" {
			status, conclusion = "completed", a.conclusion
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"total_count":1,"jobs":[{"id":1,"name":"build","status":%q,"conclusion":%q,"run_attempt":%d}]}`,
			status, conclusion, a.attempt)
	case r.Method == http.MethodGet && strings.HasSuffix(path, "/runs/4242"):
		status, conclusion := "in_progress", ""
		if a.conclusion != "" {
			status, conclusion = "completed", a.conclusion
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"status":%q,"conclusion":%q,"run_attempt":%d}`, status, conclusion, a.attempt)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (a *abandonedRunAPI) counts() (forceCancels, reruns int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.forceCancels, a.reruns
}

// abandonedWaitFixture is one cluster and one GitHub shared by every Provisioner newP
// builds, so two of them are a restart or two replicas.
type abandonedWaitFixture struct {
	c      client.Client
	api    *abandonedRunAPI
	target *stubTarget
	clock  *testClock
	newP   func() *Provisioner
}

func newAbandonedWaitFixture(t *testing.T) *abandonedWaitFixture {
	t.Helper()
	api := &abandonedRunAPI{attempt: 1}
	srv := httptest.NewServer(http.HandlerFunc(api.handle))
	t.Cleanup(srv.Close)
	f := &abandonedWaitFixture{
		c:     fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).Build(),
		api:   api,
		clock: newTestClock(),
		target: &stubTarget{
			key:  client.ObjectKey{Namespace: "team-a", Name: "gpu"},
			spec: &ResolvedSpec{MaxEvictionRetries: 2},
		},
	}
	f.newP = func() *Provisioner {
		p := ledgerProvisioner(f.c, srv)
		p.now = f.clock.now
		p.Metrics.AbandonedRunRerunWaits = prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "t_q1430_abandoned_run_rerun_waits_total",
		}, []string{"namespace", "runner_group", "outcome"})
		return p
	}
	return f
}

func (f *abandonedWaitFixture) abandon(p *Provisioner) {
	p.forceCancelAbandonedRun(context.Background(), f.target, "myorg", "myrepo", "4242", evictionTierScaleSet,
		discardLog, rerunDisruption{key: "pod-a", job: "build"})
}

// placeWorker binds a worker pod of the set now, which is the capacity-returned signal.
func (f *abandonedWaitFixture) placeWorker(t *testing.T, name string) {
	t.Helper()
	pod := workerPod(name, "gpu", f.clock.now())
	pod.Namespace = "team-a"
	require.NoError(t, f.c.Create(context.Background(), pod))
}

func (f *abandonedWaitFixture) parked(t *testing.T, p *Provisioner) map[string]*abandonedWait {
	t.Helper()
	l, _, err := p.readRerunLedger(context.Background(), f.target)
	require.NoError(t, err)
	return l.Abandoned
}

// failWaitEnds makes every write that would end a fired wait fail until the returned flag
// is cleared, leaving the wait in the ledger beside the re-run it parked.
func (f *abandonedWaitFixture) failWaitEnds() *atomic.Bool {
	var failing atomic.Bool
	failing.Store(true)
	f.c = interceptor.NewClient(f.c.(client.WithWatch), interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if cm, ok := obj.(*corev1.ConfigMap); ok && failing.Load() {
				var l rerunLedger
				if json.Unmarshal([]byte(cm.Data[rerunLedgerDataKey]), &l) == nil && len(l.Pending) > 0 && l.Abandoned["4242"] == nil {
					return errors.New("the AGC died before this write")
				}
			}
			return c.Update(ctx, obj, opts...)
		},
	})
	return &failing
}

// TestAbandonedWait_SurvivesARestart is the defect: an AGC restarted while an abandoned
// run waits for capacity adopts the wait from the failure ledger and re-runs the run once
// a worker is placed. The run reads cancelled throughout, so the re-run lands only where
// the new process still tells GAG's own cancel from a user's.
func TestAbandonedWait_SurvivesARestart(t *testing.T) {
	ctx := context.Background()
	f := newAbandonedWaitFixture(t)
	before := f.newP()
	f.abandon(before)

	cancels, _ := f.api.counts()
	require.Equal(t, 1, cancels)
	w := f.parked(t, before)["4242"]
	require.NotNil(t, w, "the wait is parked in the ledger")
	assert.Equal(t, abandonedWait{
		ExpiresAt:     f.clock.now().Add(defaultAbandonedRerunWaitWindow + abandonedWaitExpiryGrace),
		AbandonedAt:   f.clock.now(),
		Repository:    "myorg/myrepo",
		Disruption:    "pod-a",
		Job:           "build",
		FailedAttempt: 1,
	}, *w)

	after := f.newP()
	f.clock.advance(time.Minute)
	f.placeWorker(t, "bound")
	f.clock.advance(time.Minute)
	sweepAndWait(t, after, ctx, 0)

	require.NoError(t, after.AdoptPendingReruns(ctx, f.target))
	sweepAndWait(t, after, ctx, 1)
	sweepPendingAndWait(t, after, ctx, 1)

	_, reruns := f.api.counts()
	assert.Equal(t, 1, reruns, "the restarted AGC re-runs the run its predecessor cancelled")
	assert.Zero(t, testutil.ToFloat64(after.Metrics.EvictionRerunWithheld.WithLabelValues(
		"team-a", "gpu", recoveryCauseAbandoned, rerunWithheldReasonRunCancelled)),
		"GAG's own cancel is not read as a user's")
	assert.Equal(t, 1.0, testutil.ToFloat64(after.Metrics.AbandonedRunRerunWaits.WithLabelValues(
		"team-a", "gpu", abandonedRerunOutcomeCapacityReturned)))
	assert.Empty(t, f.parked(t, after), "a fired wait leaves the ledger")

	// The predecessor, standing in for a replica that still holds the wait in memory, finds
	// it claimed.
	sweepAndWait(t, before, ctx, 0)
	_, reruns = f.api.counts()
	assert.Equal(t, 1, reruns, "a wait is fired by one process")
}

// TestAbandonedWait_TwoReplicasReRunOnce: during a rollout both AGCs can reap one stuck
// worker and force-cancel its run, and both sweep the wait that follows.
func TestAbandonedWait_TwoReplicasReRunOnce(t *testing.T) {
	ctx := context.Background()
	f := newAbandonedWaitFixture(t)
	replicas := []*Provisioner{f.newP(), f.newP()}
	var wg sync.WaitGroup
	for _, p := range replicas {
		wg.Go(func() { f.abandon(p) })
	}
	wg.Wait()
	cancels, _ := f.api.counts()
	require.Equal(t, 2, cancels, "both replicas must reach GitHub, or this is not the overlap")

	f.clock.advance(time.Minute)
	f.placeWorker(t, "bound")
	f.clock.advance(time.Minute)
	for _, p := range replicas {
		wg.Go(func() {
			for _, done := range p.sweepAbandonedReruns(ctx) {
				<-done
			}
			for _, done := range p.sweepPendingReruns(ctx) {
				<-done
			}
		})
	}
	wg.Wait()
	for range 3 {
		f.clock.advance(10 * time.Minute)
		for _, p := range replicas {
			for _, done := range p.sweepPendingReruns(ctx) {
				<-done
			}
		}
	}

	_, reruns := f.api.counts()
	assert.Equal(t, 1, reruns, "one abandoned run is re-run once, whichever replica fires it")
	for _, p := range replicas {
		assert.Zero(t, testutil.CollectAndCount(p.Metrics.EvictionRerunFailures),
			"the replica GitHub refused must not report a failed recovery")
	}
	assert.Empty(t, f.parked(t, replicas[0]), "a fired wait leaves the ledger")
}

// TestAbandonedWait_AUsersCancelWhileParkedStands: a user who re-runs the run and cancels
// that attempt while the wait is parked is not undone by the AGC that adopts it.
func TestAbandonedWait_AUsersCancelWhileParkedStands(t *testing.T) {
	ctx := context.Background()
	f := newAbandonedWaitFixture(t)
	f.abandon(f.newP())

	f.api.mu.Lock()
	f.api.attempt, f.api.conclusion = 2, runConclusionCancelled
	f.api.mu.Unlock()

	after := f.newP()
	require.NoError(t, after.AdoptPendingReruns(ctx, f.target))
	f.clock.advance(time.Minute)
	f.placeWorker(t, "bound")
	f.clock.advance(time.Minute)
	sweepAndWait(t, after, ctx, 1)

	_, reruns := f.api.counts()
	assert.Zero(t, reruns, "the user's cancel of attempt 2 stands")
	assert.Equal(t, 1.0, testutil.ToFloat64(after.Metrics.EvictionRerunWithheld.WithLabelValues(
		"team-a", "gpu", recoveryCauseAbandoned, rerunWithheldReasonRunCancelled)))
}

// TestAbandonedWait_ExpiryAfterARestartIsAnEvent:a wait adopted by a restarted AGC and
// never released by a placed worker ends with a Warning Event naming the run.
func TestAbandonedWait_ExpiryAfterARestartIsAnEvent(t *testing.T) {
	ctx := context.Background()
	f := newAbandonedWaitFixture(t)
	f.abandon(f.newP())

	after := f.newP()
	require.NoError(t, after.AdoptPendingReruns(ctx, f.target))
	f.clock.advance(defaultAbandonedRerunWaitWindow)
	sweepAndWait(t, after, ctx, 0)

	_, reruns := f.api.counts()
	assert.Zero(t, reruns)
	assert.Equal(t, 1.0, testutil.ToFloat64(after.Metrics.AbandonedRunRerunWaits.WithLabelValues(
		"team-a", "gpu", abandonedRerunOutcomeExpired)))
	require.Contains(t, f.target.events, "AbandonedRunRerunExpired")
	assert.Contains(t, f.target.messages[len(f.target.messages)-1], "run 4242")
	assert.Empty(t, f.parked(t, after), "an expired wait leaves the ledger")
}

// TestAbandonedWait_AnUnwritableLedgerKeepsTheWaitInProcess: a ledger this AGC may not
// write leaves the wait in process memory, where it still fires.
func TestAbandonedWait_AnUnwritableLedgerKeepsTheWaitInProcess(t *testing.T) {
	ctx := context.Background()
	f := newAbandonedWaitFixture(t)
	p := f.newP()
	require.NoError(t, p.recordSelfCancel(ctx, f.target, "1", 1, nil))
	freezeLedger(t, f.c, f.target)

	f.abandon(p)
	e, ok := p.peekAbandonedRerun(abandonedRerunKey{owner: f.target.Key(), runID: "4242"})
	require.True(t, ok, "the wait is kept")
	assert.False(t, e.parked)

	f.clock.advance(time.Minute)
	f.placeWorker(t, "bound")
	f.clock.advance(time.Minute)
	sweepAndWait(t, p, ctx, 1)
	cancels, _ := f.api.counts()
	assert.Equal(t, 1, cancels)
}

// TestAbandonedWait_AClaimTheLedgerRefusesWaits: a parked wait whose claim cannot be
// written is not fired, since another process may fire it, and is kept for the next pass.
func TestAbandonedWait_AClaimTheLedgerRefusesWaits(t *testing.T) {
	ctx := context.Background()
	f := newAbandonedWaitFixture(t)
	p := f.newP()
	f.abandon(p)
	freezeLedger(t, f.c, f.target)

	f.clock.advance(time.Minute)
	f.placeWorker(t, "bound")
	f.clock.advance(time.Minute)
	sweepAndWait(t, p, ctx, 0)

	_, reruns := f.api.counts()
	assert.Zero(t, reruns)
	_, ok := p.peekAbandonedRerun(abandonedRerunKey{owner: f.target.Key(), runID: "4242"})
	assert.True(t, ok, "the wait is kept for the next pass")
}

// TestAbandonedWait_ACrashBetweenParkAndClaimReFiresIt: the wait leaves the ledger only
// after the re-run has parked, so a process that dies between the two writes leaves both,
// and the AGC that adopts the wait fires it again on the slot it already holds.
func TestAbandonedWait_ACrashBetweenParkAndClaimReFiresIt(t *testing.T) {
	ctx := context.Background()
	f := newAbandonedWaitFixture(t)
	dying := f.failWaitEnds()
	before := f.newP()
	f.abandon(before)
	f.clock.advance(time.Minute)
	f.placeWorker(t, "bound")
	f.clock.advance(time.Minute)
	sweepAndWait(t, before, ctx, 1)

	l, _, err := before.readRerunLedger(ctx, f.target)
	require.NoError(t, err)
	require.Len(t, l.Pending, 1, "the re-run parked")
	require.NotNil(t, l.Abandoned["4242"], "the wait outlives the crash")

	dying.Store(false)
	after := f.newP()
	require.NoError(t, after.AdoptPendingReruns(ctx, f.target))
	sweepAndWait(t, after, ctx, 1)
	sweepPendingAndWait(t, after, ctx, 1)

	_, reruns := f.api.counts()
	assert.Equal(t, 1, reruns)
	l, _, err = after.readRerunLedger(ctx, f.target)
	require.NoError(t, err)
	assert.Equal(t, 1, l.Reruns["4242"].Count, "the second firing resumes the slot the first reserved")
	assert.Empty(t, l.Abandoned)
}

// fireAndKeepWait abandons pod-a's run and fires its re-run once a worker is placed, with
// the write that ends the wait failing. released also has the pending sweep make the
// re-run, which leaves the ledger no pending entry.
func (f *abandonedWaitFixture) fireAndKeepWait(t *testing.T, released bool) *Provisioner {
	t.Helper()
	ctx := context.Background()
	failing := f.failWaitEnds()
	p := f.newP()
	f.abandon(p)
	f.clock.advance(time.Minute)
	f.placeWorker(t, "bound")
	f.clock.advance(time.Minute)
	sweepAndWait(t, p, ctx, 1)
	wantReruns, wantPending := 0, 1
	if released {
		sweepPendingAndWait(t, p, ctx, 1)
		wantReruns, wantPending = 1, 0
	}
	failing.Store(false)

	_, reruns := f.api.counts()
	require.Equal(t, wantReruns, reruns)
	l, _, err := p.readRerunLedger(ctx, f.target)
	require.NoError(t, err)
	require.Len(t, l.Pending, wantPending)
	require.NotNil(t, l.Abandoned["4242"], "the wait must outlive its re-run, or this is not the state")
	return p
}

// TestAbandonedWait_ALeftoverWaitDoesNotReportExpiry: a wait left in the ledger after its
// re-run parked, adopted once its window has closed, ends without telling the operator to
// re-run by hand a run the AGC has re-run or is about to.
func TestAbandonedWait_ALeftoverWaitDoesNotReportExpiry(t *testing.T) {
	for _, tc := range []struct {
		name     string
		released bool
	}{
		{"the re-run is pending", false},
		{"the re-run was made", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newAbandonedWaitFixture(t)
			f.fireAndKeepWait(t, tc.released)

			after := f.newP()
			require.NoError(t, after.AdoptPendingReruns(ctx, f.target))
			f.clock.advance(defaultAbandonedRerunWaitWindow)
			sweepAndWait(t, after, ctx, 0)

			assert.NotContains(t, f.target.events, "AbandonedRunRerunExpired")
			assert.Zero(t, testutil.ToFloat64(after.Metrics.AbandonedRunRerunWaits.WithLabelValues(
				"team-a", "gpu", abandonedRerunOutcomeExpired)))
			assert.Empty(t, f.parked(t, after), "the leftover wait leaves the ledger")
			_, waiting := after.peekAbandonedRerun(abandonedRerunKey{owner: f.target.Key(), runID: "4242"})
			assert.False(t, waiting)

			for _, done := range after.sweepPendingReruns(ctx) {
				<-done
			}
			_, reruns := f.api.counts()
			assert.Equal(t, 1, reruns, "the run is re-run once either way")
		})
	}
}

// TestAbandonedWait_AnotherWorkersRerunDoesNotSilenceExpiry: a re-run the ledger holds for
// a different worker of the same attempt may not cover the abandoned job, so the wait's
// expiry is still reported.
func TestAbandonedWait_AnotherWorkersRerunDoesNotSilenceExpiry(t *testing.T) {
	ctx := context.Background()
	f := newAbandonedWaitFixture(t)
	p := f.newP()
	f.abandon(p)
	_, _, err := p.reserveScaleSetRerun(ctx, f.target, "4242",
		&rerunDisruption{key: "pod-b", job: "test", failedAttempt: 1, scope: rerunScopeJob}, recoveryCauseEviction, 2, nil)
	require.NoError(t, err)

	after := f.newP()
	require.NoError(t, after.AdoptPendingReruns(ctx, f.target))
	f.clock.advance(defaultAbandonedRerunWaitWindow)
	sweepAndWait(t, after, ctx, 0)

	assert.Contains(t, f.target.events, "AbandonedRunRerunExpired")
	assert.Equal(t, 1.0, testutil.ToFloat64(after.Metrics.AbandonedRunRerunWaits.WithLabelValues(
		"team-a", "gpu", abandonedRerunOutcomeExpired)))
}

// TestAbandonedWait_ALeftoverWaitYieldsToALaterAbandonment: a run abandoned again after its
// re-run waits its own window, rather than taking the start time and the worker of a wait
// its first abandonment left behind.
func TestAbandonedWait_ALeftoverWaitYieldsToALaterAbandonment(t *testing.T) {
	ctx := context.Background()
	f := newAbandonedWaitFixture(t)
	p := f.fireAndKeepWait(t, true)
	f.clock.advance(defaultAbandonedRerunWaitWindow)

	p.forceCancelAbandonedRun(ctx, f.target, "myorg", "myrepo", "4242", evictionTierScaleSet,
		discardLog, rerunDisruption{key: "pod-b", job: "build"})
	w := f.parked(t, p)["4242"]
	require.NotNil(t, w)
	assert.Equal(t, "pod-b", w.Disruption)
	assert.Equal(t, 2, w.FailedAttempt)
	assert.True(t, w.AbandonedAt.Equal(f.clock.now()), "the wait runs from the second abandonment")

	sweepAndWait(t, p, ctx, 0)
	assert.NotContains(t, f.target.events, "AbandonedRunRerunExpired")
	f.clock.advance(time.Minute)
	f.placeWorker(t, "bound-again")
	f.clock.advance(time.Minute)
	sweepAndWait(t, p, ctx, 1)
	sweepPendingAndWait(t, p, ctx, 1)
	_, reruns := f.api.counts()
	assert.Equal(t, 2, reruns, "the second abandonment is re-run too")
}

// abandonAgain has p force-cancel the run for pod-b, in the attempt pod-a's re-run started.
func (f *abandonedWaitFixture) abandonAgain(t *testing.T, p *Provisioner) {
	t.Helper()
	// The pod that released the first re-run is gone, or it would release this one too.
	bound := workerPod("bound", "gpu", f.clock.now())
	bound.Namespace = "team-a"
	require.NoError(t, f.c.Delete(context.Background(), bound))
	p.forceCancelAbandonedRun(context.Background(), f.target, "myorg", "myrepo", "4242", evictionTierScaleSet,
		discardLog, rerunDisruption{key: "pod-b", job: "build"})
	w := f.parked(t, p)["4242"]
	require.NotNil(t, w)
	require.Equal(t, "pod-b", w.Disruption)
}

// TestAbandonedWait_AnAdoptedLeftoverYieldsToALaterAbandonment: an AGC restarted inside a
// leftover wait's window holds it in memory when the run is abandoned again. The second
// abandonment is still re-run once capacity returns, and reported where it never does.
func TestAbandonedWait_AnAdoptedLeftoverYieldsToALaterAbandonment(t *testing.T) {
	for _, capacity := range []bool{true, false} {
		t.Run(fmt.Sprintf("capacity=%t", capacity), func(t *testing.T) {
			ctx := context.Background()
			f := newAbandonedWaitFixture(t)
			f.fireAndKeepWait(t, true)
			p := f.newP()
			require.NoError(t, p.AdoptPendingReruns(ctx, f.target))
			f.clock.advance(5 * time.Minute)
			f.abandonAgain(t, p)

			if !capacity {
				f.clock.advance(defaultAbandonedRerunWaitWindow)
				sweepAndWait(t, p, ctx, 0)
				assert.Contains(t, f.target.events, "AbandonedRunRerunExpired")
				return
			}
			f.clock.advance(time.Minute)
			f.placeWorker(t, "bound-again")
			sweepAndWait(t, p, ctx, 1)
			sweepPendingAndWait(t, p, ctx, 1)
			_, reruns := f.api.counts()
			assert.Equal(t, 2, reruns, "each abandonment is re-run")
			assert.Empty(t, f.parked(t, p))
		})
	}
}

// TestAbandonedWait_AReplicaHoldingALeftoverLeavesTheLaterWait: a replica that adopted the
// leftover before the run was abandoned again ends its own copy, by expiry or by firing,
// and not the later wait the ledger now holds.
func TestAbandonedWait_AReplicaHoldingALeftoverLeavesTheLaterWait(t *testing.T) {
	for _, capacity := range []bool{true, false} {
		t.Run(fmt.Sprintf("capacity=%t", capacity), func(t *testing.T) {
			ctx := context.Background()
			f := newAbandonedWaitFixture(t)
			p := f.fireAndKeepWait(t, true)
			rival := f.newP()
			require.NoError(t, rival.AdoptPendingReruns(ctx, f.target))
			f.clock.advance(20 * time.Minute)
			f.abandonAgain(t, p)
			f.clock.advance(time.Minute)
			if capacity {
				f.placeWorker(t, "bound-again")
			} else {
				f.clock.advance(15 * time.Minute)
			}
			sweepAndWait(t, rival, ctx, 0)
			assert.NotContains(t, f.target.events, "AbandonedRunRerunExpired")
			require.NotNil(t, f.parked(t, p)["4242"], "the later wait is not the rival's to end")

			if !capacity {
				f.placeWorker(t, "bound-again")
			}
			sweepAndWait(t, p, ctx, 1)
			sweepPendingAndWait(t, p, ctx, 1)
			_, reruns := f.api.counts()
			assert.Equal(t, 2, reruns)
		})
	}
}

// TestAbandonedWait_AnotherReplicasLiveWaitIsShared: a replica that abandons a second job
// of the run while the ledger holds a live wait of another's waits on that one, so the run
// is re-run though the replica that parked it is gone.
func TestAbandonedWait_AnotherReplicasLiveWaitIsShared(t *testing.T) {
	ctx := context.Background()
	f := newAbandonedWaitFixture(t)
	f.abandon(f.newP())
	f.clock.advance(time.Minute)
	p := f.newP()
	p.forceCancelAbandonedRun(ctx, f.target, "myorg", "myrepo", "4242", evictionTierScaleSet,
		discardLog, rerunDisruption{key: "pod-b", job: "build"})
	require.Equal(t, "pod-a", f.parked(t, p)["4242"].Disruption)

	f.placeWorker(t, "bound")
	sweepAndWait(t, p, ctx, 1)
	sweepPendingAndWait(t, p, ctx, 1)
	_, reruns := f.api.counts()
	assert.Equal(t, 1, reruns)
	assert.Empty(t, f.parked(t, p))
}

// TestAbandonedWait_AFiredWaitEndsOnlyItself: the write that ends a fired wait leaves one a
// later abandonment parked before it.
func TestAbandonedWait_AFiredWaitEndsOnlyItself(t *testing.T) {
	ctx := context.Background()
	f := newAbandonedWaitFixture(t)
	p := f.newP()
	f.abandon(p)
	key := abandonedRerunKey{owner: f.target.Key(), runID: "4242"}
	later, ok := p.peekAbandonedRerun(key)
	require.True(t, ok)
	fired := later
	fired.disruption.key = "pod-earlier"
	recovered := make(chan struct{})
	close(recovered)

	<-p.endAbandonedWait(ctx, key, fired, recovered, discardLog)
	require.NotNil(t, f.parked(t, p)["4242"])
	<-p.endAbandonedWait(ctx, key, later, recovered, discardLog)
	assert.Empty(t, f.parked(t, p))
}

// freezeLedger raises target's ledger's minWriterVersion past this AGC's, so every write
// is refused while reads still parse.
func freezeLedger(t *testing.T, c client.Client, target *stubTarget) {
	t.Helper()
	(&pendingFaults{ledger: c}).freezeLedger(t, target)
}

// TestAbandonedWait_ATimedOutLeftoverIsNotReported: a wait whose re-run was already made ends
// without an Event even where the write removing it times out, whether or not that write
// landed.
func TestAbandonedWait_ATimedOutLeftoverIsNotReported(t *testing.T) {
	for _, fate := range writeFates {
		t.Run(string(fate), func(t *testing.T) {
			ctx := context.Background()
			f := newAbandonedWaitFixture(t)
			f.fireAndKeepWait(t, true)
			p := f.newP()
			require.NoError(t, p.AdoptPendingReruns(ctx, f.target))
			f.target.events = nil
			api := newHungAPI(t)
			p.Client = interceptor.NewClient(p.Client.(client.WithWatch), api.funcs())
			p.ledgerWriteContext = newExpiringContext
			f.clock.advance(defaultAbandonedRerunWaitWindow)
			api.hang(scaleSetRerunLedgerConfigMapName("gpu"), fate, 1)
			for range 3 {
				sweepAndWait(t, p, ctx, 0)
				api.deliverLate()
			}
			require.Len(t, api.reached, 1)
			assert.Empty(t, f.target.events)
			assert.Empty(t, f.parked(t, p))
		})
	}
}
