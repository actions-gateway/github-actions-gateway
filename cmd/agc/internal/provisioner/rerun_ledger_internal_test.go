package provisioner

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/actions-gateway/github-actions-gateway/agc/internal/runnercore"
)

// The scale-set re-run budget in the per-set failure ledger. These tests pin the
// two defects it fixes — a restart refilling the budget, and two disruptions of one
// attempt landing two re-runs — plus the reservation's four outcomes, GAG's own
// force-cancel record, and the version rules that let two AGC versions share the object.

// ledgerRunAPI fakes the run GET and the rerun POST the way GitHub answers them: an
// accepted re-run starts the next attempt, and a POST while that attempt is in progress
// is refused "already running". The GET reports the current attempt.
type ledgerRunAPI struct {
	mu         sync.Mutex
	conclusion string
	attempt    int
	inProgress bool
	reruns     atomic.Int64
	// holdUntil, where set, keeps the run in progress until it reports true: GitHub does
	// not conclude a run until every disrupted job has concluded too.
	holdUntil func() bool
}

// set concludes the run's current attempt as attempt, with conclusion.
func (a *ledgerRunAPI) set(conclusion string, attempt int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.conclusion, a.attempt, a.inProgress = conclusion, attempt, false
}

// handle answers r, reporting whether it accepted a re-run.
func (a *ledgerRunAPI) handle(w http.ResponseWriter, r *http.Request) bool {
	held := a.holdUntil != nil && !a.holdUntil()
	a.mu.Lock()
	defer a.mu.Unlock()
	if held {
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"status":"in_progress","conclusion":"","run_attempt":%d}`, a.attempt)
			return false
		}
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, alreadyRunningBody)
		return false
	}
	if r.Method == http.MethodGet {
		status, conclusion := "completed", a.conclusion
		if a.inProgress {
			status, conclusion = "in_progress", ""
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"status":%q,"conclusion":%q,"run_attempt":%d}`, status, conclusion, a.attempt)
		return false
	}
	if a.inProgress {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, alreadyRunningBody)
		return false
	}
	a.attempt++
	a.inProgress = true
	a.reruns.Add(1)
	w.WriteHeader(http.StatusCreated)
	return true
}

func (a *ledgerRunAPI) server(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { a.handle(w, r) }))
	t.Cleanup(srv.Close)
	return srv
}

func ledgerMetrics() *runnercore.Metrics {
	return &runnercore.Metrics{
		EvictionRetries: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "t_q1182_eviction_retries_total",
		}, []string{"namespace", "runner_group", "cause"}),
		EvictionRetriesExhausted: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "t_q1182_eviction_retries_exhausted_total",
		}, []string{"namespace", "runner_group", "cause"}),
		EvictionRerunFailures: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "t_q1182_eviction_rerun_failures_total",
		}, []string{"namespace", "runner_group", "cause", "reason"}),
		EvictionRerunWithheld: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "t_q1182_eviction_rerun_withheld_total",
		}, []string{"namespace", "runner_group", "cause", "reason"}),
		AbandonedRunForceCancels: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "t_q1182_abandoned_run_force_cancels_total",
		}, []string{"namespace", "runner_group", "outcome"}),
	}
}

// ledgerProvisioner is one AGC process against a shared fake cluster and GitHub. Two
// built on one client are a restart, or two replicas.
func ledgerProvisioner(c client.Client, srv *httptest.Server) *Provisioner {
	p := NewProvisioner(c, ledgerMetrics(), nil)
	p.TokenFunc = func(context.Context) (string, error) { return "tok", nil }
	p.GitHubAPIURL = srv.URL
	p.HTTPClient = srv.Client()
	p.EvictionRerunRetryInterval = time.Millisecond
	// A loop refused for this long has re-run twice or been swallowed; fail on it
	// rather than wait out the 15-minute default.
	p.EvictionRerunWindow = 5 * time.Second
	return p
}

func ledgerFixture(t *testing.T) (client.Client, *ledgerRunAPI, *httptest.Server, *stubTarget) {
	t.Helper()
	api := &ledgerRunAPI{conclusion: "failure", attempt: 1}
	srv := api.server(t)
	c := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).Build()
	target := &stubTarget{key: client.ObjectKey{Namespace: "team-a", Name: "gpu"}, spec: &ResolvedSpec{MaxEvictionRetries: 2}}
	return c, api, srv, target
}

var discardLog = slog.New(slog.NewTextHandler(io.Discard, nil))

func evictScaleSet(p *Provisioner, target Target, runID string, maxRetries int, cause string, d rerunDisruption) {
	<-p.handleEviction(context.Background(), target, "myorg", "myrepo", runID, discardLog,
		maxRetries, 0, evictionTierScaleSet, cause, d)
}

// TestScaleSetBudget_SurvivesARestart is the headline: a budget in
// process memory lets a restarted AGC re-run a run whose budget was spent. A second
// Provisioner on the same cluster is the restart.
func TestScaleSetBudget_SurvivesARestart(t *testing.T) {
	c, api, srv, target := ledgerFixture(t)

	before := ledgerProvisioner(c, srv)
	evictScaleSet(before, target, "4242", 1, recoveryCauseEviction, rerunDisruption{key: "pod-a"})
	require.Equal(t, int64(1), api.reruns.Load())

	// GAG's re-run landed and its attempt failed again, after the restart.
	api.set("failure", 2)
	after := ledgerProvisioner(c, srv)
	evictScaleSet(after, target, "4242", 1, recoveryCauseEviction, rerunDisruption{key: "pod-b"})

	assert.Equal(t, int64(1), api.reruns.Load(), "a restart must not refill the run's budget")
	assert.Equal(t, float64(1), testutil.ToFloat64(after.Metrics.EvictionRetriesExhausted.WithLabelValues(
		"team-a", "gpu", recoveryCauseEviction)))
	assert.Contains(t, target.events, "EvictionRetriesExhausted")
}

// TestScaleSetBudget_ZeroIsOffNotExhausted: a budget of 0 withholds every re-run without
// touching the exhausted counter the shipped alert pages on, while a budget that was
// spent still increments it.
func TestScaleSetBudget_ZeroIsOffNotExhausted(t *testing.T) {
	cases := []struct {
		name          string
		maxRetries    int
		wantReruns    int64
		wantExhausted float64
		wantWithheld  float64
		wantEvent     string
		unwantedEvent string
	}{
		{"budget of 0", 0, 0, 0, 2, "EvictionRerunWithheld", "EvictionRetriesExhausted"},
		{"budget of 1, spent", 1, 1, 1, 0, "EvictionRetriesExhausted", "EvictionRerunWithheld"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, api, srv, target := ledgerFixture(t)
			p := ledgerProvisioner(c, srv)

			evictScaleSet(p, target, "4242", tc.maxRetries, recoveryCauseEviction, rerunDisruption{key: "pod-a"})
			// The first re-run's attempt failed again, so the second disruption is not merged.
			api.set("failure", 2)
			evictScaleSet(p, target, "4242", tc.maxRetries, recoveryCauseEviction, rerunDisruption{key: "pod-b"})

			assert.Equal(t, tc.wantReruns, api.reruns.Load())
			assert.Equal(t, tc.wantExhausted, testutil.ToFloat64(p.Metrics.EvictionRetriesExhausted.WithLabelValues(
				"team-a", "gpu", recoveryCauseEviction)))
			assert.Equal(t, tc.wantWithheld, testutil.ToFloat64(p.Metrics.EvictionRerunWithheld.WithLabelValues(
				"team-a", "gpu", recoveryCauseEviction, rerunWithheldReasonRetriesDisabled)))
			assert.Contains(t, target.events, tc.wantEvent)
			assert.NotContains(t, target.events, tc.unwantedEvent)
		})
	}
}

// TestScaleSetBudget_AMergeIntoADeadReservationStillReRuns is the review finding on
// the merge: disruption A reserved attempt 1 and its process died before its re-run
// landed, so A's claim keeps it from ever being re-driven. B, a later disruption of the
// same attempt, merges into that reservation, and must re-run the run itself rather than
// trust a re-run nobody will make. It spends no slot doing it.
func TestScaleSetBudget_AMergeIntoADeadReservationStillReRuns(t *testing.T) {
	ctx := context.Background()
	c, api, srv, target := ledgerFixture(t)
	dead := ledgerProvisioner(c, srv)
	got, _, err := dead.reserveScaleSetRerun(ctx, target, "4242", &rerunDisruption{key: "pod-a", failedAttempt: 1}, recoveryCauseEviction, 2, nil)
	require.NoError(t, err)
	require.Equal(t, rerunReserved, got)

	after := ledgerProvisioner(c, srv)
	evictScaleSet(after, target, "4242", 2, recoveryCauseDeletion, rerunDisruption{key: "pod-b"})

	assert.Equal(t, int64(1), api.reruns.Load(), "the merged disruption re-runs the attempt the dead reservation never did")
	l, _, err := after.readRerunLedger(ctx, target)
	require.NoError(t, err)
	assert.Equal(t, 1, l.Reruns["4242"].Count, "taking over a reservation spends no slot")
}

// TestScaleSetBudget_ALandedReservationCoversLaterDisruptions is the other side: once
// the reserved re-run has landed, the run is past the attempt, and neither a merged
// disruption nor the same disruption resumed after its claim expired re-runs it again.
func TestScaleSetBudget_ALandedReservationCoversLaterDisruptions(t *testing.T) {
	ctx := context.Background()
	c, api, srv, target := ledgerFixture(t)
	p := ledgerProvisioner(c, srv)
	evictScaleSet(p, target, "4242", 2, recoveryCauseEviction, rerunDisruption{key: "pod-a"})
	require.Equal(t, int64(1), api.reruns.Load())
	api.set("failure", 2) // GAG's re-run concluded

	evictScaleSet(p, target, "4242", 2, recoveryCauseEviction, rerunDisruption{key: "pod-b", failedAttempt: 1})
	evictScaleSet(p, target, "4242", 2, recoveryCauseEviction, rerunDisruption{key: "pod-a", failedAttempt: 1})

	assert.Equal(t, int64(1), api.reruns.Load(), "an attempt GAG already re-ran is not re-run again")
	l, _, err := p.readRerunLedger(ctx, target)
	require.NoError(t, err)
	assert.Equal(t, 1, l.Reruns["4242"].Count)
}

// TestScaleSetBudget_ARunWithNoAttemptIsNotBudgeted pins the guard on a run read that
// names no run_attempt: every attempt would merge into one key, so it withholds.
func TestScaleSetBudget_ARunWithNoAttemptIsNotBudgeted(t *testing.T) {
	c, api, srv, target := ledgerFixture(t)
	api.set("failure", 0)
	p := ledgerProvisioner(c, srv)

	evictScaleSet(p, target, "4242", 2, recoveryCauseEviction, rerunDisruption{key: "pod-a"})

	assert.Equal(t, int64(0), api.reruns.Load())
	assert.Equal(t, float64(1), testutil.ToFloat64(p.Metrics.EvictionRerunFailures.WithLabelValues(
		"team-a", "gpu", recoveryCauseEviction, rerunFailureReasonAPIError)))
}

// TestScaleSetBudget_ConcurrentDisruptionsOfOneAttemptMerge runs many disruptions of one
// attempt at once, across two replicas, under -race: exactly one re-run and one slot,
// with every disruption recorded against it.
func TestScaleSetBudget_ConcurrentDisruptionsOfOneAttemptMerge(t *testing.T) {
	const disruptions = 16
	c, api, srv, target := ledgerFixture(t)
	replicas := []*Provisioner{ledgerProvisioner(c, srv), ledgerProvisioner(c, srv)}
	api.mu.Lock()
	api.holdUntil = func() bool {
		l, _, err := replicas[0].readRerunLedger(context.Background(), target)
		if err != nil || l.Reruns["4242"] == nil || l.Reruns["4242"].Attempts["1"] == nil {
			return false
		}
		return len(l.Reruns["4242"].Attempts["1"].Disruptions) == disruptions
	}
	api.mu.Unlock()

	var wg sync.WaitGroup
	for i := range disruptions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			evictScaleSet(replicas[i%2], target, "4242", 2, recoveryCauseEviction,
				rerunDisruption{key: fmt.Sprintf("pod-%d", i)})
		}()
	}
	wg.Wait()

	assert.Equal(t, int64(1), api.reruns.Load(), "one attempt's disruptions share one re-run")
	for _, p := range replicas {
		assert.Equal(t, float64(0), testutil.ToFloat64(p.Metrics.EvictionRerunFailures.WithLabelValues(
			"team-a", "gpu", recoveryCauseEviction, rerunFailureReasonBudgetUnrecorded)),
			"a replica's burst of writes must not exhaust the other's conflict retries")
		assert.Equal(t, float64(0), testutil.ToFloat64(p.Metrics.EvictionRerunFailures.WithLabelValues(
			"team-a", "gpu", recoveryCauseEviction, rerunFailureReasonNeverConcluded)),
			"every merged disruption sees the landed re-run and stops, rather than retrying into a second one")
	}
	l, _, err := replicas[0].readRerunLedger(context.Background(), target)
	require.NoError(t, err)
	require.Contains(t, l.Reruns, "4242")
	assert.Equal(t, 1, l.Reruns["4242"].Count)
	assert.Len(t, l.Reruns["4242"].Attempts["1"].Disruptions, disruptions)
}

// TestScaleSetBudget_ReservationOutcomes walks resume, merge, refuse and reserve.
func TestScaleSetBudget_ReservationOutcomes(t *testing.T) {
	ctx := context.Background()
	c, _, srv, target := ledgerFixture(t)
	p := ledgerProvisioner(c, srv)
	reserve := func(key, job string, attempt int) (rerunReservation, int) {
		t.Helper()
		got, n, err := p.reserveScaleSetRerun(ctx, target, "77", &rerunDisruption{key: key, job: job, failedAttempt: attempt}, recoveryCauseEviction, 2, nil)
		require.NoError(t, err)
		return got, n
	}

	got, n := reserve("pod-a", "build", 1)
	assert.Equal(t, rerunReserved, got)
	assert.Equal(t, 1, n)

	got, n = reserve("pod-a", "build", 1)
	assert.Equal(t, rerunResumed, got, "the same disruption re-uses its reservation")
	assert.Equal(t, 1, n)

	got, _ = reserve("pod-b", "test", 1)
	assert.Equal(t, rerunMerged, got, "a FailedJobs re-run of attempt 1 covers every job that failed in it")

	got, n = reserve("pod-c", "build", 2)
	assert.Equal(t, rerunReserved, got, "a failure in GAG's re-run is a new attempt")
	assert.Equal(t, 2, n)

	got, _ = reserve("pod-d", "build", 3)
	assert.Equal(t, rerunRefused, got)

	got, _ = reserve("pod-e", "lint", 2)
	assert.Equal(t, rerunMerged, got, "a merge spends no slot, so it is allowed at an exhausted budget")

	l, _, err := p.readRerunLedger(ctx, target)
	require.NoError(t, err)
	r := l.Reruns["77"]
	assert.Equal(t, 2, r.Count)
	assert.Equal(t, []string{"pod-a", "pod-b"}, r.Attempts["1"].Disruptions)
	assert.Equal(t, []string{"build", "test"}, r.Attempts["1"].Jobs)
	assert.NotContains(t, r.Attempts, "3", "a refused disruption records nothing")
	assert.WithinDuration(t, p.nowFn().Add(rerunRecordTTL), r.ExpiresAt, time.Minute)
}

// TestScaleSetBudget_ASingleJobRerunDoesNotAbsorbAnotherJob pins scope: a re-run that
// covered one job does not cover a second job's disruption in the same attempt.
func TestScaleSetBudget_ASingleJobRerunDoesNotAbsorbAnotherJob(t *testing.T) {
	ctx := context.Background()
	c, _, srv, target := ledgerFixture(t)
	p := ledgerProvisioner(c, srv)
	require.NoError(t, p.updateRerunLedger(ctx, target, func(l *rerunLedger, now time.Time) bool {
		l.Reruns["77"] = &rerunRecord{ExpiresAt: now.Add(time.Hour), Count: 1, Attempts: map[string]*rerunAttempt{
			"1": {Scope: rerunScopeJob, Cause: "oom", Jobs: []string{"build"}, Disruptions: []string{"77/build"}},
		}}
		return true
	}))

	got, _, err := p.reserveScaleSetRerun(ctx, target, "77", &rerunDisruption{key: "pod-b", job: "test", failedAttempt: 1}, recoveryCauseEviction, 2, nil)
	require.NoError(t, err)
	assert.Equal(t, rerunReserved, got, "the second job reserves its own re-run")
	l, _, err := p.readRerunLedger(ctx, target)
	require.NoError(t, err)
	assert.Equal(t, 2, l.Reruns["77"].Count)
	assert.Equal(t, []string{"77/build", "pod-b"}, l.Reruns["77"].Attempts["1"].Disruptions, "the first still resumes its own slot")
	assert.Equal(t, rerunScopeFailedJobs, l.Reruns["77"].Attempts["1"].Scope, "an arm re-runs every failed job")

	got, _, err = p.reserveScaleSetRerun(ctx, target, "78", &rerunDisruption{key: "pod-c", job: "build", failedAttempt: 1}, recoveryCauseEviction, 2, nil)
	require.NoError(t, err)
	assert.Equal(t, rerunReserved, got, "another run's record does not cover this one")
}

// TestScaleSetBudget_SelfCancelIsNotAUsersCancel pins the per-attempt record of GAG's
// own force-cancel: the deletion arm withholds a cancelled run, except the attempt GAG
// cancelled itself. A user's cancel of a later attempt is still withheld.
func TestScaleSetBudget_SelfCancelIsNotAUsersCancel(t *testing.T) {
	for _, tc := range []struct {
		name          string
		selfCancelled int
		wantReruns    int64
	}{
		{"GAG cancelled this attempt", 3, 1},
		{"a user cancelled a later attempt", 2, 0},
		{"nothing recorded", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			c, api, srv, target := ledgerFixture(t)
			api.set("cancelled", 3)
			p := ledgerProvisioner(c, srv)
			if tc.selfCancelled > 0 {
				require.NoError(t, p.recordSelfCancel(ctx, target, "811", tc.selfCancelled, nil))
			}

			evictScaleSet(p, target, "811", 2, recoveryCauseDeletion, rerunDisruption{key: "pod-a"})

			assert.Equal(t, tc.wantReruns, api.reruns.Load())
			assert.Equal(t, float64(1-tc.wantReruns), testutil.ToFloat64(p.Metrics.EvictionRerunWithheld.WithLabelValues(
				"team-a", "gpu", recoveryCauseDeletion, rerunWithheldReasonRunCancelled)))
		})
	}
}

// TestScaleSetBudget_AbandonedArmRecordsItsCancel pins the write side: the scale-set
// abandoned arm records the attempt it force-cancels before cancelling, and the re-run
// it registers is judged against that attempt.
func TestScaleSetBudget_AbandonedArmRecordsItsCancel(t *testing.T) {
	ctx := context.Background()
	c, api, srv, target := ledgerFixture(t)
	api.set("", 4)
	p := ledgerProvisioner(c, srv)

	p.forceCancelAbandonedRun(ctx, target, "myorg", "myrepo", "900", evictionTierScaleSet, discardLog,
		rerunDisruption{key: "pod-a"})

	assert.Equal(t, 4, p.selfCancelledAttempt(ctx, target, "900"))
	e, ok := p.peekAbandonedRerun(abandonedRerunKey{owner: target.Key(), runID: "900"})
	require.True(t, ok)
	assert.Equal(t, rerunDisruption{key: "pod-a", failedAttempt: 4}, e.disruption)
}

// TestScaleSetBudget_AbandonedArmWithholdsAUsersCancel pins the user-cancel case: a run a user already
// cancelled is not recorded as GAG's cancel, force-cancelled or registered for a re-run,
// so no later arm's run_cancelled check takes the user's cancel for GAG's. The run is
// withheld before the force-cancel POST, so the case holds whatever GitHub would answer
// a force-cancel of a concluded run.
func TestScaleSetBudget_AbandonedArmWithholdsAUsersCancel(t *testing.T) {
	for _, tc := range []struct {
		name          string
		selfCancelled int
		wantWithheld  bool
	}{
		{"a user cancelled this attempt", 0, true},
		{"a user cancelled a later attempt than GAG did", 2, true},
		{"GAG cancelled this attempt for another abandoned job", 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			c, api, srv, target := ledgerFixture(t)
			api.set(runConclusionCancelled, 3)
			p := ledgerProvisioner(c, srv)
			if tc.selfCancelled > 0 {
				require.NoError(t, p.recordSelfCancel(ctx, target, "900", tc.selfCancelled, nil))
			}

			p.forceCancelAbandonedRun(ctx, target, "myorg", "myrepo", "900", evictionTierScaleSet, discardLog,
				rerunDisruption{key: "pod-a"})

			withheld := testutil.ToFloat64(p.Metrics.EvictionRerunWithheld.WithLabelValues(
				"team-a", "gpu", recoveryCauseAbandoned, rerunWithheldReasonRunCancelled))
			_, registered := p.peekAbandonedRerun(abandonedRerunKey{owner: target.Key(), runID: "900"})
			if !tc.wantWithheld {
				assert.Equal(t, float64(0), withheld)
				assert.True(t, registered, "GAG's own cancel still registers the re-run")
				return
			}
			assert.Equal(t, float64(1), withheld)
			assert.Contains(t, target.events, "EvictionRerunWithheld")
			assert.Equal(t, int64(0), api.reruns.Load(), "no force-cancel POST for a run already cancelled")
			assert.Equal(t, float64(0), testutil.ToFloat64(p.Metrics.AbandonedRunForceCancels.WithLabelValues(
				"team-a", "gpu", "cancelled")))
			assert.False(t, registered, "a user's cancel is not re-run once capacity returns")
			assert.Equal(t, tc.selfCancelled, p.selfCancelledAttempt(ctx, target, "900"),
				"the user's attempt is not recorded as GAG's cancel")

			// Another job of the run, lost on the deletion arm, still honours the cancel.
			evictScaleSet(p, target, "900", 2, recoveryCauseDeletion, rerunDisruption{key: "pod-b"})
			assert.Equal(t, int64(0), api.reruns.Load(), "the user's cancel is never undone by a re-run")
		})
	}
}

// TestScaleSetBudget_UnwritableLedgerWithholds pins the failure direction: a decision
// that cannot be recorded withholds the re-run, counted as budget_unrecorded.
func TestScaleSetBudget_UnwritableLedgerWithholds(t *testing.T) {
	c, api, srv, target := ledgerFixture(t)
	p := ledgerProvisioner(c, srv)
	writeLedger(t, c, target, `{"version":2,"minWriterVersion":2,"reruns":{}}`)

	evictScaleSet(p, target, "4242", 2, recoveryCauseEviction, rerunDisruption{key: "pod-a"})

	assert.Equal(t, int64(0), api.reruns.Load(), "never a re-run without a recorded slot")
	assert.Equal(t, float64(1), testutil.ToFloat64(p.Metrics.EvictionRerunFailures.WithLabelValues(
		"team-a", "gpu", recoveryCauseEviction, rerunFailureReasonBudgetUnrecorded)))
	assert.Contains(t, target.events, "EvictionRerunFailed")
}

// TestRerunLedger_KnownNamesAreTheDeclaredOnes: a declared field missing from its names
// is also carried as unknown, and the stale copy is written where the field is omitted.
func TestRerunLedger_KnownNamesAreTheDeclaredOnes(t *testing.T) {
	for _, tc := range []struct {
		record any
		names  []string
	}{
		{rerunLedger{}, rerunLedgerNames}, {rerunRecord{}, rerunRecordNames}, {rerunAttempt{}, rerunAttemptNames},
		{failureRecord{}, failureRecordNames}, {memoryFloor{}, memoryFloorNames}, {pendingRerun{}, pendingRerunNames},
	} {
		var declared []string
		for f := range reflect.TypeOf(tc.record).Fields() {
			if f.IsExported() {
				name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
				declared = append(declared, name)
			}
		}
		assert.ElementsMatch(t, declared, tc.names, "%T", tc.record)
	}
}

// TestRerunLedger_OlderWriterPreservesWhatItDoesNotKnow is the rollback case: a newer
// AGC's fields and maps survive this version's compare-and-swap, and a map it does not
// understand is still aged by each entry's expiresAt.
func TestRerunLedger_OlderWriterPreservesWhatItDoesNotKnow(t *testing.T) {
	ctx := context.Background()
	c, _, srv, target := ledgerFixture(t)
	p := ledgerProvisioner(c, srv)
	live := p.nowFn().Add(time.Hour).UTC().Format(time.RFC3339)
	expired := p.nowFn().Add(-time.Hour).UTC().Format(time.RFC3339)
	writeLedger(t, c, target, `{
		"version": 3, "minWriterVersion": 1, "futureTop": {"a": 1},
		"reruns": {"77": {"expiresAt": "`+live+`", "count": 1, "futureRecord": true,
			"attempts": {"1": {"scope": "FailedJobs", "cause": "oom", "disruptions": ["x"], "futureAttempt": "y"}}}},
		"failures": {"900/build": {"expiresAt": "`+live+`", "failedAt": "`+live+`", "jobID": "j0", "memoryFloor": "6Gi"}},
		"futureMap": {"keep": {"expiresAt": "`+live+`", "jobID": "j1"},
		            "drop": {"expiresAt": "`+expired+`", "jobID": "j2"},
		            "undated": {"jobID": "j3"}}
	}`)

	got, _, err := p.reserveScaleSetRerun(ctx, target, "78", &rerunDisruption{key: "pod-a", failedAttempt: 1}, recoveryCauseEviction, 2, nil)
	require.NoError(t, err)
	require.Equal(t, rerunReserved, got)

	var doc map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(readLedgerData(t, c, target)), &doc))
	assert.JSONEq(t, `3`, string(doc["version"]), "an older writer does not downgrade the schema")
	assert.JSONEq(t, `{"a": 1}`, string(doc["futureTop"]))
	assert.JSONEq(t, `{"keep": {"expiresAt": "`+live+`", "jobID": "j1"}, "undated": {"jobID": "j3"}}`, string(doc["futureMap"]),
		"an unknown map keeps its live and undated entries and loses its expired one")
	assert.Contains(t, string(doc["failures"]), `"memoryFloor":"6Gi"`, "a failure record keeps a field it does not know")
	var reruns map[string]map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(doc["reruns"], &reruns))
	assert.JSONEq(t, `true`, string(reruns["77"]["futureRecord"]))
	assert.Contains(t, string(reruns["77"]["attempts"]), `"futureAttempt":"y"`)
	assert.Contains(t, reruns, "78")
}

// TestRerunLedger_ExpiredBudgetsAreDropped ages the budget map by expiresAt.
func TestRerunLedger_ExpiredBudgetsAreDropped(t *testing.T) {
	ctx := context.Background()
	c, _, srv, target := ledgerFixture(t)
	p := ledgerProvisioner(c, srv)
	expired := p.nowFn().Add(-time.Minute).UTC().Format(time.RFC3339)
	writeLedger(t, c, target, `{"version":1,"minWriterVersion":1,"reruns":{"old":{"expiresAt":"`+expired+`","count":2}}}`)

	_, _, err := p.reserveScaleSetRerun(ctx, target, "new", &rerunDisruption{key: "pod-a", failedAttempt: 1}, recoveryCauseEviction, 2, nil)
	require.NoError(t, err)

	l, _, err := p.readRerunLedger(ctx, target)
	require.NoError(t, err)
	assert.NotContains(t, l.Reruns, "old")
	assert.Contains(t, l.Reruns, "new")
}

// TestRerunLedger_CapRefusesRatherThanEvicts pins the cap: a write that would pass it
// fails, and no budget is dropped to make room.
func TestRerunLedger_CapRefusesRatherThanEvicts(t *testing.T) {
	ctx := context.Background()
	c, _, srv, target := ledgerFixture(t)
	p := ledgerProvisioner(c, srv)
	live := p.nowFn().Add(time.Hour).UTC().Format(time.RFC3339)
	writeLedger(t, c, target, `{"version":1,"minWriterVersion":1,"padding":"`+strings.Repeat("x", rerunLedgerMaxBytes)+`",
		"reruns":{"77":{"expiresAt":"`+live+`","count":1}}}`)
	before := readLedgerData(t, c, target)

	_, _, err := p.reserveScaleSetRerun(ctx, target, "78", &rerunDisruption{key: "pod-a", failedAttempt: 1}, recoveryCauseEviction, 2, nil)
	require.ErrorIs(t, err, errRerunLedgerFull)
	assert.Equal(t, before, readLedgerData(t, c, target), "nothing is written past the cap")
}

// TestRerunLedger_CapHoldsEnoughBudgets measures how many runs' budgets fit under the
// cap before a reservation is refused, for a record at the field's ceiling
// (maxEvictionRetries: 10, every attempt recorded, long names) and at the default
// (2). The floors are what the operator docs quote.
func TestRerunLedger_CapHoldsEnoughBudgets(t *testing.T) {
	for _, tc := range []struct {
		name               string
		reruns, nameLength int
		floor              int
	}{
		{"maximal", 10, 100, 200},
		{"default", 2, 40, 1_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const sample = 100
			l := &rerunLedger{Version: rerunLedgerVersion, MinWriterVersion: rerunLedgerMinWriterVersion, Reruns: map[string]*rerunRecord{}}
			for i := range sample {
				r := &rerunRecord{ExpiresAt: time.Now(), Count: tc.reruns, SelfCancelledAttempt: 49, Attempts: map[string]*rerunAttempt{}}
				for a := 1; a <= tc.reruns; a++ {
					r.Attempts[fmt.Sprint(40+a)] = &rerunAttempt{Scope: rerunScopeFailedJobs, Cause: recoveryCauseAbandoned,
						Jobs: []string{strings.Repeat("j", tc.nameLength)}, Disruptions: []string{strings.Repeat("p", 63)}}
				}
				l.Reruns[fmt.Sprint(20_000_000_000+i)] = r
			}
			b, err := json.Marshal(l)
			require.NoError(t, err)
			fit := rerunLedgerMaxBytes * sample / len(b)
			t.Logf("%d bytes per run, %d runs fit", len(b)/sample, fit)
			assert.GreaterOrEqual(t, fit, tc.floor)
		})
	}
}

func writeLedger(t *testing.T, c client.Client, target *stubTarget, data string) {
	t.Helper()
	require.NoError(t, c.Create(context.Background(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: target.key.Namespace, Name: scaleSetRerunLedgerConfigMapName(target.key.Name)},
		Data:       map[string]string{rerunLedgerDataKey: data},
	}))
}

func readLedgerData(t *testing.T, c client.Client, target *stubTarget) string {
	t.Helper()
	var cm corev1.ConfigMap
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{
		Namespace: target.key.Namespace, Name: scaleSetRerunLedgerConfigMapName(target.key.Name)}, &cm))
	return cm.Data[rerunLedgerDataKey]
}
