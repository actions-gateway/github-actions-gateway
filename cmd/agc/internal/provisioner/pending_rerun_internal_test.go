package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// sweepPendingAndWait runs one pending sweep, requires it to release want parked
// re-runs, and waits for each to finish.
func sweepPendingAndWait(t *testing.T, p *Provisioner, ctx context.Context, want int) {
	t.Helper()
	released := p.sweepPendingReruns(ctx)
	require.Len(t, released, want, "parked re-runs released by this sweep")
	for _, done := range released {
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("a released re-run never finished")
		}
	}
}

// testClock is a settable clock for p.now.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func newTestClock() *testClock { return &testClock{t: time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)} }

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// pendingFixture is a set whose run 4242 is still running, as a long matrix is after one
// of its jobs failed, until concluded is set.
func pendingFixture(t *testing.T) (*Provisioner, *ledgerRunAPI, *stubTarget, *atomic.Bool, *testClock, func() *Provisioner) {
	t.Helper()
	p, api, target, concluded, clock, newP, _ := pendingFixtureWith(t)
	return p, api, target, concluded, clock, newP
}

// pendingFaults are failures pendingFixtureWith's GitHub serves ahead of the run API:
// readStatus, where non-zero, answers that many run reads with its status code, and a
// rerun POST waits on rerunGate, where set, before it is answered. gets counts every run
// read, and ledger is the client the set's failure ledger lives in.
type pendingFaults struct {
	mu         sync.Mutex
	readStatus int
	reads      int
	rerunGate  chan struct{}
	gets       atomic.Int64
	ledger     client.Client
}

// freezeLedger raises the ledger's minWriterVersion past this AGC's, so every write to it
// is refused while reads still parse.
func (f *pendingFaults) freezeLedger(t *testing.T, target *stubTarget) {
	t.Helper()
	var cm corev1.ConfigMap
	require.NoError(t, f.ledger.Get(context.Background(), client.ObjectKey{
		Namespace: target.key.Namespace, Name: scaleSetRerunLedgerConfigMapName(target.key.Name)}, &cm))
	var raw map[string]any
	require.NoError(t, json.Unmarshal([]byte(cm.Data[rerunLedgerDataKey]), &raw))
	raw["minWriterVersion"] = 99
	b, err := json.Marshal(raw)
	require.NoError(t, err)
	cm.Data[rerunLedgerDataKey] = string(b)
	require.NoError(t, f.ledger.Update(context.Background(), &cm))
}

func (f *pendingFaults) failReads(status, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readStatus, f.reads = status, n
}

func pendingFixtureWith(t *testing.T) (*Provisioner, *ledgerRunAPI, *stubTarget, *atomic.Bool, *testClock, func() *Provisioner, *pendingFaults) {
	t.Helper()
	c, api, _, target := ledgerFixture(t)
	target.spec = &ResolvedSpec{MaxEvictionRetries: 2}
	concluded := &atomic.Bool{}
	api.holdUntil = concluded.Load
	faults := &pendingFaults{ledger: c}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			faults.gets.Add(1)
		}
		faults.mu.Lock()
		status, gate := 0, faults.rerunGate
		if r.Method == http.MethodGet && faults.reads > 0 {
			status = faults.readStatus
			faults.reads--
		}
		faults.mu.Unlock()
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		if r.Method == http.MethodPost && gate != nil {
			<-gate
		}
		api.handle(w, r)
	}))
	t.Cleanup(srv.Close)
	clock := newTestClock()
	newP := func() *Provisioner {
		p := ledgerProvisioner(c, srv)
		p.now = clock.now
		return p
	}
	return newP(), api, target, concluded, clock, newP, faults
}

func parkOOM(p *Provisioner, target Target, pod string) {
	evictScaleSet(p, target, "4242", 2, recoveryCauseOOM, rerunDisruption{key: pod, job: "build", park: true})
}

// TestPendingRerun_WaitsForTheRunToConclude is the defect: the re-run waits past the
// arms' 15-minute window for a run whose siblings are still running, holding the slot it
// reserved when the class fired, and lands once the run concludes.
func TestPendingRerun_WaitsForTheRunToConclude(t *testing.T) {
	ctx := context.Background()
	p, api, target, concluded, clock, _ := pendingFixture(t)

	parkOOM(p, target, "pod-a")
	require.Zero(t, api.reruns.Load(), "a parked re-run is not made while the run is running")
	assert.Equal(t, float64(1), testutil.ToFloat64(p.Metrics.EvictionRetries.WithLabelValues(
		"team-a", "gpu", recoveryCauseOOM)), "the slot is taken when the class fires")
	l, _, err := p.readRerunLedger(ctx, target)
	require.NoError(t, err)
	e := l.Pending[failureKey("4242", "build")]
	require.NotNil(t, e)
	assert.Equal(t, 1, e.FailedAttempt)
	assert.Equal(t, "myorg/myrepo", e.Repository)
	assert.Equal(t, "pod-a", e.Disruption)

	clock.advance(time.Hour)
	sweepPendingAndWait(t, p, ctx, 0)
	require.Zero(t, api.reruns.Load(), "an hour in, still running: still waiting")

	concluded.Store(true)
	clock.advance(10 * time.Minute)
	sweepPendingAndWait(t, p, ctx, 1)

	assert.Equal(t, int64(1), api.reruns.Load())
	assert.Equal(t, float64(1), testutil.ToFloat64(p.Metrics.EvictionRetries.WithLabelValues(
		"team-a", "gpu", recoveryCauseOOM)), "the release resumes the slot rather than taking another")
	assert.Zero(t, testutil.ToFloat64(p.Metrics.EvictionRerunFailures.WithLabelValues(
		"team-a", "gpu", recoveryCauseOOM, rerunFailureReasonNeverConcluded)))
	l, _, err = p.readRerunLedger(ctx, target)
	require.NoError(t, err)
	assert.Empty(t, l.Pending, "a released entry leaves the ledger")

	sweepPendingAndWait(t, p, ctx, 0)
	assert.Empty(t, p.pendingSets.snapshot(), "a set with nothing parked leaves the sweep")
}

// TestPendingRerun_SurvivesARestart is the open design question: a new process finds
// the set through AdoptPendingReruns, which the reconciler calls for every set, and
// releases the entry its predecessor parked.
func TestPendingRerun_SurvivesARestart(t *testing.T) {
	ctx := context.Background()
	before, api, target, concluded, clock, newP := pendingFixture(t)
	parkOOM(before, target, "pod-a")

	after := newP()
	concluded.Store(true)
	clock.advance(time.Minute)
	sweepPendingAndWait(t, after, ctx, 0)
	require.Zero(t, api.reruns.Load(), "a new process sweeps no set it has not been handed")

	require.NoError(t, after.AdoptPendingReruns(ctx, target))
	sweepPendingAndWait(t, after, ctx, 1)

	assert.Equal(t, int64(1), api.reruns.Load())
	assert.Zero(t, testutil.ToFloat64(after.Metrics.EvictionRetries.WithLabelValues(
		"team-a", "gpu", recoveryCauseOOM)), "the predecessor's slot is resumed, not a second one taken")

	sweepPendingAndWait(t, after, ctx, 0)
	require.NoError(t, after.AdoptPendingReruns(ctx, target))
	assert.Empty(t, after.pendingSets.snapshot(), "adoption is once per process; an emptied set is not re-added")
}

// TestPendingRerun_SurvivesAnUnrelatedJobsReRun: somebody re-running another job of the
// run moves its attempt without re-running the parked one, so the entry waits for the new
// attempt to conclude and is then released; a re-run of the job itself drops it.
func TestPendingRerun_SurvivesAnUnrelatedJobsReRun(t *testing.T) {
	lint, lost := ranInAttempt(time.Now(), "lint", "gpu-new", "success"), carriedJob(time.Now(), "build", "gpu-old", "failure")
	for _, tc := range []struct {
		name string
		// first, where set, is the first list, read of an attempt seconds old.
		first, jobs  []map[string]any
		jobsStatus   int
		wantReruns   int64
		wantReleased int
	}{
		{"another job was re-run", nil, []map[string]any{lint, lost}, 0, 1, 1},
		{"another job was re-run, and this one is not listed yet", []map[string]any{lint}, []map[string]any{lint, lost}, 0, 1, 1},
		{"this job was re-run", nil, []map[string]any{ranInAttempt(time.Now(), "build", "gpu-new", "failure")}, 0, 0, 0},
		{"the list is refused", nil, nil, http.StatusForbidden, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			concluded := false
			api := &futilityAPI{jobs: tc.jobs, jobsStatus: tc.jobsStatus, runAt: func(call int) map[string]any {
				switch {
				case call == 1:
					return failedRun(time.Now(), map[string]any{"status": "in_progress", "conclusion": nil})
				case !concluded:
					run := secondAttempt(time.Now(), map[string]any{"status": "in_progress", "conclusion": nil})
					if tc.first != nil {
						run["run_started_at"] = time.Now().Add(-3 * time.Second).Format(time.RFC3339)
					}
					return run
				}
				return secondAttempt(time.Now(), nil)
			}}
			if tc.first != nil {
				api.jobsAt = func(call int) []map[string]any {
					if call == 1 {
						return tc.first
					}
					return tc.jobs
				}
			}
			p, target := futilityFixture(t, api)
			target.spec = &ResolvedSpec{MaxEvictionRetries: 2}
			clock := newTestClock()
			p.now = clock.now
			parkOOM(p, target, "pod-a")

			clock.advance(time.Minute)
			sweepPendingAndWait(t, p, ctx, 0)
			require.Zero(t, api.reruns.Load(), "the new attempt is still running")
			concluded = true
			clock.advance(time.Minute)
			sweepPendingAndWait(t, p, ctx, tc.wantReleased)

			assert.Equal(t, tc.wantReruns, api.reruns.Load())
			l, _, err := p.readRerunLedger(ctx, target)
			require.NoError(t, err)
			assert.Empty(t, l.Pending)
			assert.Equal(t, 1, l.Reruns["4242"].Count, "the release resumes the parked slot")
		})
	}
}

// TestPendingRerun_ExpiresAfterADay: a run that never concludes is reported
// run_never_concluded and its entry dropped, rather than polled forever.
func TestPendingRerun_ExpiresAfterADay(t *testing.T) {
	ctx := context.Background()
	p, api, target, _, clock, _ := pendingFixture(t)
	parkOOM(p, target, "pod-a")

	clock.advance(pendingRerunMaxWait - time.Minute)
	sweepPendingAndWait(t, p, ctx, 0)
	require.Zero(t, testutil.ToFloat64(p.Metrics.EvictionRerunFailures.WithLabelValues(
		"team-a", "gpu", recoveryCauseOOM, rerunFailureReasonNeverConcluded)))

	clock.advance(time.Minute)
	sweepPendingAndWait(t, p, ctx, 0)

	assert.Zero(t, api.reruns.Load())
	assert.Equal(t, float64(1), testutil.ToFloat64(p.Metrics.EvictionRerunFailures.WithLabelValues(
		"team-a", "gpu", recoveryCauseOOM, rerunFailureReasonNeverConcluded)))
	assert.Contains(t, target.events, "EvictionRerunFailed")
	l, _, err := p.readRerunLedger(ctx, target)
	require.NoError(t, err)
	assert.Empty(t, l.Pending)
}

// TestPendingRerun_AdoptedPastADayReadsTheRunFirst: a run that concluded while
// no process swept is released by the process that adopts it past the 24-hour mark,
// rather than expired unread as never concluding.
func TestPendingRerun_AdoptedPastADayReadsTheRunFirst(t *testing.T) {
	ctx := context.Background()
	before, api, target, concluded, clock, newP := pendingFixture(t)
	parkOOM(before, target, "pod-a")

	concluded.Store(true)
	clock.advance(pendingRerunMaxWait + 30*time.Minute)
	after := newP()
	require.NoError(t, after.AdoptPendingReruns(ctx, target))
	sweepPendingAndWait(t, after, ctx, 1)

	assert.Equal(t, int64(1), api.reruns.Load())
	assert.Zero(t, testutil.ToFloat64(after.Metrics.EvictionRerunFailures.WithLabelValues(
		"team-a", "gpu", recoveryCauseOOM, rerunFailureReasonNeverConcluded)))
	l, _, err := after.readRerunLedger(ctx, target)
	require.NoError(t, err)
	assert.Empty(t, l.Pending)
}

// TestPendingRerun_TheFinalReadIsBounded: a run that cannot be read at the 24-hour mark is
// read again at the poll cadence for pendingRerunFinalReadWindow, then expires as never
// concluded rather than being released or polled on.
func TestPendingRerun_TheFinalReadIsBounded(t *testing.T) {
	ctx := context.Background()
	p, api, target, concluded, clock, _, faults := pendingFixtureWith(t)
	parkOOM(p, target, "pod-a")

	concluded.Store(true)
	faults.failReads(http.StatusInternalServerError, 1000)
	clock.advance(pendingRerunMaxWait)
	before := faults.gets.Load()
	for i := 0; i < 62; i++ {
		sweepPendingAndWait(t, p, ctx, 0)
		clock.advance(30 * time.Second)
	}

	assert.Zero(t, api.reruns.Load())
	assert.Equal(t, int64(4), faults.gets.Load()-before, "the read at 24 h, then one every 10 minutes to 24.5 h")
	assert.Equal(t, float64(1), testutil.ToFloat64(p.Metrics.EvictionRerunFailures.WithLabelValues(
		"team-a", "gpu", recoveryCauseOOM, rerunFailureReasonNeverConcluded)))
	l, _, err := p.readRerunLedger(ctx, target)
	require.NoError(t, err)
	assert.Empty(t, l.Pending, "the failed reads end the wait")
}

// TestPendingRerun_TheFinalReadRetriesAFailure: one bad answer at the 24-hour mark costs
// a poll, not the re-run.
func TestPendingRerun_TheFinalReadRetriesAFailure(t *testing.T) {
	ctx := context.Background()
	p, api, target, concluded, clock, _, faults := pendingFixtureWith(t)
	parkOOM(p, target, "pod-a")

	concluded.Store(true)
	faults.failReads(http.StatusTooManyRequests, 1)
	clock.advance(pendingRerunMaxWait)
	sweepPendingAndWait(t, p, ctx, 0)
	clock.advance(10 * time.Minute)
	sweepPendingAndWait(t, p, ctx, 1)

	assert.Equal(t, int64(1), api.reruns.Load())
	assert.Zero(t, testutil.ToFloat64(p.Metrics.EvictionRerunFailures.WithLabelValues(
		"team-a", "gpu", recoveryCauseOOM, rerunFailureReasonNeverConcluded)))
}

// TestPendingRerun_AnUnwritableLedgerKeepsTheCadence: an
// expiry whose ledger write fails leaves the entry for a later sweep, which must wait out
// the poll cadence rather than read the run on every 30-second tick.
func TestPendingRerun_AnUnwritableLedgerKeepsTheCadence(t *testing.T) {
	ctx := context.Background()
	p, _, target, _, clock, _, faults := pendingFixtureWith(t)
	parkOOM(p, target, "pod-a")

	faults.freezeLedger(t, target)
	clock.advance(pendingRerunMaxWait)
	before := faults.gets.Load()
	for i := 0; i < 20; i++ {
		sweepPendingAndWait(t, p, ctx, 0)
		clock.advance(30 * time.Second)
	}

	assert.Equal(t, int64(1), faults.gets.Load()-before, "ten minutes of sweeps read the run once")
	l, _, err := p.readRerunLedger(ctx, target)
	require.NoError(t, err)
	assert.Len(t, l.Pending, 1, "the entry the write could not drop is still parked")
}

// TestPendingRerun_ReRunAtTheDeadlineIsDropped: a run already re-run past the failed
// attempt at the 24-hour mark is dropped as at any other read, not reported.
func TestPendingRerun_ReRunAtTheDeadlineIsDropped(t *testing.T) {
	ctx := context.Background()
	p, api, target, concluded, clock, _ := pendingFixture(t)
	parkOOM(p, target, "pod-a")

	api.set("failure", 2)
	concluded.Store(true)
	clock.advance(pendingRerunMaxWait)
	sweepPendingAndWait(t, p, ctx, 0)

	assert.Zero(t, api.reruns.Load())
	assert.Zero(t, testutil.ToFloat64(p.Metrics.EvictionRerunFailures.WithLabelValues(
		"team-a", "gpu", recoveryCauseOOM, rerunFailureReasonNeverConcluded)))
	l, _, err := p.readRerunLedger(ctx, target)
	require.NoError(t, err)
	assert.Empty(t, l.Pending)
}

// TestPendingRerun_DroppedWhenTheRunWasReRun: release judges against the attempt the job
// failed in, so a run someone re-ran while the entry waited is not re-run again, even
// once that attempt concludes.
func TestPendingRerun_DroppedWhenTheRunWasReRun(t *testing.T) {
	ctx := context.Background()
	p, api, target, concluded, clock, _ := pendingFixture(t)
	parkOOM(p, target, "pod-a")

	api.set("failure", 2)
	concluded.Store(true)
	clock.advance(time.Minute)
	sweepPendingAndWait(t, p, ctx, 0)

	assert.Zero(t, api.reruns.Load())
	l, _, err := p.readRerunLedger(ctx, target)
	require.NoError(t, err)
	assert.Empty(t, l.Pending)
}

// TestPendingRerun_PollCadenceBoundsTheReads: the widening cadence keeps a day-long wait
// near the design's 190 reads.
func TestPendingRerun_PollCadenceBoundsTheReads(t *testing.T) {
	var s pendingSets
	t0 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	reads := 0
	for age := time.Duration(0); age < pendingRerunMaxWait; age += 30 * time.Second {
		if s.due("e", "r", age, t0.Add(age), time.Time{}) {
			reads++
		}
	}
	assert.InDelta(t, 190, reads, 5)
}

// TestPendingRerun_AFailedReadRetries: over a day of
// polling a run read will fail now and then, a rate limit or a token that would not
// mint, and that must cost the entry one poll rather than its re-run.
func TestPendingRerun_AFailedReadRetries(t *testing.T) {
	ctx := context.Background()
	p, api, target, concluded, clock, _, faults := pendingFixtureWith(t)
	parkOOM(p, target, "pod-a")

	for _, status := range []int{http.StatusForbidden, http.StatusTooManyRequests, http.StatusUnauthorized} {
		faults.failReads(status, 1)
		clock.advance(time.Hour)
		sweepPendingAndWait(t, p, ctx, 0)
	}
	tokenFails := &atomic.Bool{}
	tokenFails.Store(true)
	p.TokenFunc = func(context.Context) (string, error) {
		if tokenFails.CompareAndSwap(true, false) {
			return "", assert.AnError
		}
		return "tok", nil
	}
	clock.advance(time.Hour)
	sweepPendingAndWait(t, p, ctx, 0)

	assert.Zero(t, testutil.ToFloat64(p.Metrics.EvictionRerunFailures.WithLabelValues(
		"team-a", "gpu", recoveryCauseOOM, rerunFailureReasonAPIError)))
	concluded.Store(true)
	clock.advance(time.Hour)
	sweepPendingAndWait(t, p, ctx, 1)
	assert.Equal(t, int64(1), api.reruns.Load(), "the entry survived every failed read and re-ran")
}

// TestPendingRerun_ARunThatIsGoneEndsTheWait: a 404 will not change in a day, so it is
// reported at once rather than polled to expiry.
func TestPendingRerun_ARunThatIsGoneEndsTheWait(t *testing.T) {
	ctx := context.Background()
	p, api, target, _, clock, _, faults := pendingFixtureWith(t)
	parkOOM(p, target, "pod-a")

	faults.failReads(http.StatusNotFound, 1)
	clock.advance(time.Minute)
	sweepPendingAndWait(t, p, ctx, 0)

	assert.Zero(t, api.reruns.Load())
	assert.Equal(t, float64(1), testutil.ToFloat64(p.Metrics.EvictionRerunFailures.WithLabelValues(
		"team-a", "gpu", recoveryCauseOOM, rerunFailureReasonAPIError)))
	l, _, err := p.readRerunLedger(ctx, target)
	require.NoError(t, err)
	assert.Empty(t, l.Pending)
}

// TestPendingRerun_TheEntryOutlivesItsRelease: the entry leaves the ledger only once the
// release has finished, so a process that stops mid-release leaves it for its successor
// to release again, and that release resumes the same slot.
func TestPendingRerun_TheEntryOutlivesItsRelease(t *testing.T) {
	ctx := context.Background()
	p, api, target, concluded, clock, newP, faults := pendingFixtureWith(t)
	parkOOM(p, target, "pod-a")
	gate := make(chan struct{})
	faults.mu.Lock()
	faults.rerunGate = gate
	faults.mu.Unlock()

	concluded.Store(true)
	clock.advance(time.Minute)
	released := p.sweepPendingReruns(ctx)
	require.Len(t, released, 1)

	successor := newP()
	l, _, err := successor.readRerunLedger(ctx, target)
	require.NoError(t, err)
	require.Contains(t, l.Pending, failureKey("4242", "build"), "the entry is still parked while its release is in flight")

	close(gate)
	<-released[0]
	assert.Equal(t, int64(1), api.reruns.Load())
	l, _, err = successor.readRerunLedger(ctx, target)
	require.NoError(t, err)
	assert.Empty(t, l.Pending)
}

// heldRead is a reader that keeps the first read made under a context from held from
// returning until release is closed, and closes taken when it has that read's answer.
type heldRead struct {
	client.Reader
	once           sync.Once
	taken, release chan struct{}
	// failSecond refuses the second read made under that context.
	failSecond bool
	reads      atomic.Int64
}

type heldReadKey struct{}

func (h *heldRead) held(ctx context.Context) context.Context {
	return context.WithValue(ctx, heldReadKey{}, true)
}

// holdRead makes p read through a heldRead. Call it before p has anything in flight.
func holdRead(p *Provisioner) *heldRead {
	h := &heldRead{Reader: p.Client, taken: make(chan struct{}), release: make(chan struct{})}
	p.APIReader = h
	return h
}

func (h *heldRead) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if ctx.Value(heldReadKey{}) == nil {
		return h.Reader.Get(ctx, key, obj, opts...)
	}
	if h.reads.Add(1) == 2 && h.failSecond {
		return errors.New("the API server is unavailable")
	}
	err := h.Reader.Get(ctx, key, obj, opts...)
	h.once.Do(func() {
		close(h.taken)
		<-h.release
	})
	return err
}

// sweepAfterRelease starts a sweep, holds it once it has read the ledger until the release
// in flight has finished and between has run, and waits for whatever the sweep released.
func sweepAfterRelease(p *Provisioner, h *heldRead, inFlight <-chan struct{}, finish chan struct{}, between func()) {
	swept := make(chan []<-chan struct{})
	go func() { swept <- p.sweepPendingReruns(h.held(context.Background())) }()
	<-h.taken
	close(finish)
	<-inFlight
	between()
	close(h.release)
	for _, done := range <-swept {
		<-done
	}
}

// TestPendingRerun_ASweepThatReadBeforeARelease: a sweep that read the ledger while a
// release was in flight, and reaches the entry once that release has finished, sends no
// second request, though GitHub still shows the attempt the first was made from.
func TestPendingRerun_ASweepThatReadBeforeARelease(t *testing.T) {
	ctx := context.Background()
	p, api, target, concluded, clock, _, faults := pendingFixtureWith(t)
	parkOOM(p, target, "pod-a")
	gate := make(chan struct{})
	faults.mu.Lock()
	faults.rerunGate = gate
	faults.mu.Unlock()

	held := holdRead(p)

	concluded.Store(true)
	clock.advance(time.Minute)
	released := p.sweepPendingReruns(ctx)
	require.Len(t, released, 1)

	sweepAfterRelease(p, held, released[0], gate, func() { api.set("failure", 1) })

	assert.Equal(t, int64(1), api.reruns.Load())
	assert.Empty(t, readLedger(t, p, target).Pending)
}

// TestPendingRerun_ASweepThatReadBeforeAReleaseEndsNoWait: the turns that end a wait
// rather than release it leave an entry a release has finished since to that release, and
// report no failed re-run for it.
func TestPendingRerun_ASweepThatReadBeforeAReleaseEndsNoWait(t *testing.T) {
	for name, tc := range map[string]struct {
		reason  string
		between func(*ledgerRunAPI, *pendingFaults, *testClock)
	}{
		"the run is gone": {rerunFailureReasonAPIError, func(_ *ledgerRunAPI, f *pendingFaults, _ *testClock) {
			f.failReads(http.StatusNotFound, 1)
		}},
		"the wait ends on a run that cannot be read": {rerunFailureReasonNeverConcluded, func(_ *ledgerRunAPI, f *pendingFaults, c *testClock) {
			c.advance(pendingRerunMaxWait + pendingRerunFinalReadWindow)
			f.failReads(http.StatusBadGateway, 1)
		}},
		"the wait ends on a run still running": {rerunFailureReasonNeverConcluded, func(a *ledgerRunAPI, _ *pendingFaults, c *testClock) {
			c.advance(pendingRerunMaxWait)
			a.mu.Lock()
			a.attempt, a.inProgress = 1, true
			a.mu.Unlock()
		}},
	} {
		t.Run(name, func(t *testing.T) {
			p, api, target, concluded, clock, _, faults := pendingFixtureWith(t)
			parkOOM(p, target, "pod-a")
			gate := make(chan struct{})
			faults.mu.Lock()
			faults.rerunGate = gate
			faults.mu.Unlock()
			held := holdRead(p)

			concluded.Store(true)
			clock.advance(time.Minute)
			released := p.sweepPendingReruns(context.Background())
			require.Len(t, released, 1)

			sweepAfterRelease(p, held, released[0], gate, func() { tc.between(api, faults, clock) })

			assert.Equal(t, int64(1), api.reruns.Load())
			assert.Zero(t, testutil.ToFloat64(p.Metrics.EvictionRerunFailures.WithLabelValues(
				"team-a", "gpu", recoveryCauseOOM, tc.reason)), "the re-run was made, so none failed")
		})
	}
}

// TestPendingRerun_ALedgerThatCannotBeReadAgainWaits: a turn that cannot read the ledger
// again releases nothing and gives its claim back, so a later poll releases the entry.
func TestPendingRerun_ALedgerThatCannotBeReadAgainWaits(t *testing.T) {
	p, api, target, concluded, clock, _ := pendingFixture(t)
	parkOOM(p, target, "pod-a")
	held := holdRead(p)
	held.failSecond = true
	close(held.release)

	concluded.Store(true)
	clock.advance(time.Minute)
	sweepPendingAndWait(t, p, held.held(context.Background()), 0)
	require.Zero(t, api.reruns.Load())

	clock.advance(time.Minute)
	sweepPendingAndWait(t, p, context.Background(), 1)
	assert.Equal(t, int64(1), api.reruns.Load())
}
