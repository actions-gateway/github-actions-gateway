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
	require.NoError(t, p.recordSelfCancel(ctx, f.target, "1", 1))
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
	var dying atomic.Bool
	dying.Store(true)
	f.c = interceptor.NewClient(f.c.(client.WithWatch), interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if cm, ok := obj.(*corev1.ConfigMap); ok && dying.Load() {
				var l rerunLedger
				if json.Unmarshal([]byte(cm.Data[rerunLedgerDataKey]), &l) == nil && len(l.Pending) > 0 && l.Abandoned["4242"] == nil {
					return errors.New("the AGC died before this write")
				}
			}
			return c.Update(ctx, obj, opts...)
		},
	})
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

// freezeLedger raises target's ledger's minWriterVersion past this AGC's, so every write
// is refused while reads still parse.
func freezeLedger(t *testing.T, c client.Client, target *stubTarget) {
	t.Helper()
	(&pendingFaults{ledger: c}).freezeLedger(t, target)
}
