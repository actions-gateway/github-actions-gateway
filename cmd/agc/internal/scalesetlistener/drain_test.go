package scalesetlistener_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/actions-gateway/github-actions-gateway/agc/internal/scalesetlistener"
	"github.com/actions-gateway/github-actions-gateway/scaleset"
	"github.com/actions-gateway/github-actions-gateway/scaleset/scalesettest"
)

// drainRecord is the stored record and re-run ledger a draining listener reads.
type drainRecord struct {
	mu     sync.Mutex
	state  scalesetlistener.DrainState
	err    error
	reruns bool
	checks int
	// after, when set, is applied once the record has been checked afterN times.
	after  func(*drainRecord)
	afterN int
}

func (r *drainRecord) set(f func(*drainRecord)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f(r)
}

func (r *drainRecord) check(context.Context) (scalesetlistener.DrainState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.checks++
	if r.after != nil && r.checks > r.afterN {
		r.after(r)
		r.after = nil
	}
	return r.state, r.err
}

func (r *drainRecord) checkCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.checks
}

func (r *drainRecord) rerunPending(context.Context) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reruns, nil
}

func held() *drainRecord {
	return &drainRecord{state: scalesetlistener.DrainState{Held: true}}
}

const testDrainGap = 60 * time.Millisecond

// drainListener is a draining listener on a scale set named linux.
type drainListener struct {
	*scalesetlistener.Listener
	done <-chan struct{}
	stop context.CancelFunc
}

func newDrainListener(t *testing.T, srv *scalesettest.Server, id int, rec *drainRecord, opts ...func(*scalesetlistener.Config)) *scalesetlistener.Listener {
	t.Helper()
	cfg := scalesetlistener.Config{
		Client: newClient(t, srv), ScaleSetName: "linux", OwnerName: "acme/linux",
		Provision:   func(context.Context, scalesetlistener.Job) error { return nil },
		Capacity:    fixedCapacity(1),
		PollBackoff: 5 * time.Millisecond,
		Drain: &scalesetlistener.DrainConfig{
			ScaleSetID: id, Check: rec.check, RerunPending: rec.rerunPending, ReadingGap: testDrainGap,
			CancelRun: func(context.Context, scalesetlistener.Job) error { return errors.New("this drain cancels nothing") },
		},
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	l, err := scalesetlistener.New(cfg)
	require.NoError(t, err)
	return l
}

func startDrain(t *testing.T, srv *scalesettest.Server, id int, rec *drainRecord, opts ...func(*scalesetlistener.Config)) drainListener {
	t.Helper()
	l := newDrainListener(t, srv, id, rec, opts...)
	ctx, cancel := context.WithCancel(context.Background())
	done, err := l.Start(ctx)
	if err != nil {
		cancel()
		require.NoError(t, err)
	}
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return drainListener{Listener: l, done: done, stop: cancel}
}

func (d drainListener) awaitOutcome(t *testing.T, want scalesetlistener.DrainOutcome) {
	t.Helper()
	select {
	case <-d.done:
	case <-time.After(10 * time.Second):
		t.Fatalf("the drain did not end; want %q", want)
	}
	require.Equal(t, want, d.DrainOutcome())
}

// staysDraining fails if the drain ends, or the scale set goes, within many reading gaps.
func (d drainListener) staysDraining(t *testing.T, srv *scalesettest.Server, id int) {
	t.Helper()
	select {
	case <-d.done:
		t.Fatalf("the drain ended with %q", d.DrainOutcome())
	case <-time.After(8 * testDrainGap):
	}
	requireRegistered(t, srv, id, true)
}

func requireRegistered(t *testing.T, srv *scalesettest.Server, id int, want bool) {
	t.Helper()
	_, ok := srv.ScaleSetGroupID(id)
	require.Equal(t, want, ok, "scale set registered")
}

func TestDrain_DeletesAnEmptyScaleSetAfterTheGap(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	const gap = 400 * time.Millisecond
	start := time.Now()
	d := startDrain(t, srv, id, held(), func(c *scalesetlistener.Config) { c.Drain.ReadingGap = gap })

	d.awaitOutcome(t, scalesetlistener.DrainEmptied)
	requireRegistered(t, srv, id, false)
	assert.GreaterOrEqual(t, time.Since(start), gap)
	assert.Zero(t, callCount(srv, "create-scaleset"))
}

func TestDrain_ServesQueuedJobsFirst(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	for range 3 {
		srv.Enqueue(id)
	}
	prov := &recordingProvisioner{srv: srv, scaleSetID: id}
	d := startDrain(t, srv, id, held(), withProvision(prov.provision))

	d.awaitOutcome(t, scalesetlistener.DrainEmptied)
	assert.Equal(t, 3, prov.count())
}

// A set with no room still finds a queued job, which no count shows.
func TestDrain_FullOwnerStillFindsAQueuedJob(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	srv.Enqueue(id)
	full := func(c *scalesetlistener.Config) {
		c.Capacity = fixedCapacity(0)
		c.CheckCapacity = func(context.Context) error { return scalesetlistener.ErrCapacityUnavailable }
	}
	d := startDrain(t, srv, id, held(), full)

	require.Eventually(t, func() bool { return srv.AssignedJobCount(id) == 1 }, 5*time.Second, 5*time.Millisecond)
	d.staysDraining(t, srv, id)
}

func TestDrain_WaitsForARunningJob(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	job := srv.Enqueue(id)
	var provisioned atomic.Bool
	d := startDrain(t, srv, id, held(), withProvision(func(context.Context, scalesetlistener.Job) error {
		provisioned.Store(true)
		return nil
	}))
	require.Eventually(t, provisioned.Load, 5*time.Second, 5*time.Millisecond)
	d.staysDraining(t, srv, id)

	srv.CompleteAssignedJob(id, job.JobID, "succeeded")
	d.awaitOutcome(t, scalesetlistener.DrainEmptied)
}

// takeAndForget has GitHub assign the queued job to a session that then ends without a trace.
func takeAndForget(t *testing.T, srv *scalesettest.Server, id int) {
	t.Helper()
	client, ctx := newClient(t, srv), context.Background()
	sess, err := client.CreateSession(ctx, id, "earlier")
	require.NoError(t, err)
	msg, err := client.GetMessage(ctx, sess, 1, 0)
	require.NoError(t, err)
	require.NotNil(t, msg)
	_, err = client.DeleteMessage(ctx, sess, msg.MessageID)
	require.NoError(t, err)
	require.NoError(t, client.DeleteSession(ctx, id, sess.SessionID))
}

// A job assigned to the scale set that this listener has no record of also hides the queued
// one from a poll offering one slot.
func TestDrain_ForgottenAssignedJobKeepsTheScaleSet(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	forgotten := srv.Enqueue(id)
	takeAndForget(t, srv, id)
	srv.Enqueue(id)

	prov := &recordingProvisioner{srv: srv, scaleSetID: id}
	d := startDrain(t, srv, id, held(), withProvision(prov.provision))
	d.staysDraining(t, srv, id)
	require.Zero(t, prov.count(), "the queued job must be hidden, or this test shows nothing")

	srv.CompleteAssignedJob(id, forgotten.JobID, "succeeded")
	d.awaitOutcome(t, scalesetlistener.DrainEmptied)
	assert.Equal(t, 1, prov.count())
}

func TestDrain_MissingCountsAreNotZero(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	srv.HideJobCounts(true)
	rec := held()
	d := startDrain(t, srv, id, rec)
	d.staysDraining(t, srv, id)

	rec.set(func(r *drainRecord) { r.state.Due = true })
	d.awaitOutcome(t, scalesetlistener.DrainDeadline)
	requireRegistered(t, srv, id, false)
}

func TestDrain_AWaitingRerunKeepsTheScaleSet(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	rec := held()
	rec.reruns = true
	d := startDrain(t, srv, id, rec)
	d.staysDraining(t, srv, id)

	rec.set(func(r *drainRecord) { r.reruns = false })
	d.awaitOutcome(t, scalesetlistener.DrainEmptied)
}

// hooked answers a request itself where it returns a status, and is told each read of the
// scale set by id, which is where the job counts come from: read 1 is the start's.
type hooked struct {
	next   http.RoundTripper
	reads  atomic.Int32
	onRead func(n int32)
	status func(*http.Request) int
	// running is the count of running jobs each such read reports.
	running int
}

func (h *hooked) RoundTrip(req *http.Request) (*http.Response, error) {
	if h.status != nil {
		if code := h.status(req); code != 0 {
			return &http.Response{StatusCode: code, Body: http.NoBody, Header: http.Header{}, Request: req}, nil
		}
	}
	resp, err := h.next.RoundTrip(req)
	if err == nil && h.running > 0 && req.Method == http.MethodGet && scaleSetByID.MatchString(req.URL.Path) {
		body, rerr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if rerr != nil {
			return nil, rerr
		}
		body = bytes.Replace(body, []byte(`"totalRunningJobs":0`), fmt.Appendf(nil, `"totalRunningJobs":%d`, h.running), 1)
		resp.Body, resp.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	}
	if h.onRead != nil && req.Method == http.MethodGet && scaleSetByID.MatchString(req.URL.Path) {
		h.onRead(h.reads.Add(1))
	}
	return resp, err
}

var scaleSetByID = regexp.MustCompile(`/runnerscalesets/\d+$`)

func withHook(t *testing.T, srv *scalesettest.Server, h *hooked) func(*scalesetlistener.Config) {
	return func(c *scalesetlistener.Config) {
		c.Client = newClientVia(t, srv, func(next http.RoundTripper) http.RoundTripper {
			h.next = next
			return h
		})
	}
}

// Two zero readings with every poll failing between them show nothing about the queue.
func TestDrain_FailedPollIsNotAnUnansweredOne(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	d := startDrain(t, srv, id, held(), withHook(t, srv, &hooked{status: func(req *http.Request) int {
		if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/message") {
			return http.StatusBadGateway
		}
		return 0
	}}))
	d.staysDraining(t, srv, id)
}

// Whether GitHub counts a running job as assigned too is not known.
func TestDrain_RunningCountAloneKeepsTheScaleSet(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	d := startDrain(t, srv, id, held(), withHook(t, srv, &hooked{running: 1}))
	d.staysDraining(t, srv, id)
}

// GitHub assigns a job right after the first reading and its message never comes. Only the
// second reading shows it.
func TestDrain_JobAssignedBetweenTheReadings(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	h := &hooked{onRead: func(n int32) {
		if n != 2 {
			return
		}
		srv.Enqueue(id)
		client, ctx := newClient(t, srv), context.Background()
		srv.DropSession(id)
		sess, err := client.CreateSession(ctx, id, "elsewhere")
		if !assert.NoError(t, err) {
			return
		}
		msg, err := client.GetMessage(ctx, sess, 1, 0)
		if assert.NoError(t, err) && assert.NotNil(t, msg) {
			_, err = client.DeleteMessage(ctx, sess, msg.MessageID)
			assert.NoError(t, err)
		}
		assert.NoError(t, client.DeleteSession(ctx, id, sess.SessionID))
	}}
	d := startDrain(t, srv, id, held(), withHook(t, srv, h))
	d.staysDraining(t, srv, id)
	require.Equal(t, 1, srv.AssignedJobCount(id))
}

// A job that comes and goes between the readings starts the test again.
func TestDrain_DeliveredJobRestartsTheTest(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	const gap = 400 * time.Millisecond
	prov := &recordingProvisioner{srv: srv, scaleSetID: id}
	d := startDrain(t, srv, id, held(), withProvision(prov.provision),
		func(c *scalesetlistener.Config) { c.Drain.ReadingGap = gap })
	time.Sleep(gap / 2)
	queued := time.Now()
	srv.Enqueue(id)
	d.awaitOutcome(t, scalesetlistener.DrainEmptied)
	assert.Equal(t, 1, prov.count())
	assert.GreaterOrEqual(t, time.Since(queued), gap)
}

// A worker is lost between the readings, so its job now waits in the AGC alone.
func TestDrain_RerunParkedBetweenTheReadings(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	rec := held()
	d := startDrain(t, srv, id, rec, withHook(t, srv, &hooked{onRead: func(n int32) {
		if n == 2 {
			rec.set(func(r *drainRecord) { r.reruns = true })
		}
	}}))
	d.staysDraining(t, srv, id)
}

// The last waiting re-run is made just before the ledger is read, which puts its job in
// the queue. The poll that finds it has to come after that.
func TestDrain_RerunMadeJustBeforeTheLedgerIsRead(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	var once sync.Once
	d := startDrain(t, srv, id, held(), func(c *scalesetlistener.Config) {
		c.Drain.RerunPending = func(context.Context) (bool, error) {
			once.Do(func() { srv.Enqueue(id) })
			return false, nil
		}
	})
	d.staysDraining(t, srv, id)
	require.Equal(t, 1, srv.AssignedJobCount(id))
}

// The poll goes on answering for a session GitHub has dropped, so only a refresh shows that
// the scale set may be somebody else's by now.
func TestDrain_DroppedSessionIsFoundBeforeTheDelete(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	var started atomic.Bool
	d := startDrain(t, srv, id, held(), withHook(t, srv, &hooked{status: func(req *http.Request) int {
		switch {
		case req.Method == http.MethodPatch && strings.Contains(req.URL.Path, "/sessions/"):
			return http.StatusNotFound
		case started.Load() && req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/sessions"):
			return http.StatusConflict
		}
		return 0
	}}))
	started.Store(true)
	d.staysDraining(t, srv, id)
}

func TestDrain_DeadlineDeletesWithJobsLeft(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	srv.Enqueue(id)
	rec := held()
	rec.state.Due = true
	var provisioned atomic.Int32
	d := startDrain(t, srv, id, rec, withProvision(func(context.Context, scalesetlistener.Job) error {
		provisioned.Add(1)
		return nil
	}))

	d.awaitOutcome(t, scalesetlistener.DrainDeadline)
	requireRegistered(t, srv, id, false)
	assert.Zero(t, provisioned.Load())
}

func TestDrain_KeepScaleSetEndsWithoutADelete(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	rec := held()
	rec.state.KeepScaleSet = true
	d := startDrain(t, srv, id, rec)

	d.awaitOutcome(t, scalesetlistener.DrainKept)
	requireRegistered(t, srv, id, true)
}

func TestDrain_ErasedRecordTakesNothingAndDeletesNothing(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	srv.Enqueue(id)
	var provisioned atomic.Int32
	d := startDrain(t, srv, id, &drainRecord{}, withProvision(func(context.Context, scalesetlistener.Job) error {
		provisioned.Add(1)
		return nil
	}))

	d.awaitOutcome(t, scalesetlistener.DrainNotHeld)
	requireRegistered(t, srv, id, true)
	assert.Zero(t, provisioned.Load())
	assert.Zero(t, srv.AssignedJobCount(id), "no poll may offer a slot")
	assert.False(t, srv.HasActiveSession(id))
}

// The record is erased after the poll that delivers a job and before its worker starts.
func TestDrain_RecordErasedDuringAPollStartsNoWorker(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	srv.Enqueue(id)
	rec := held()
	rec.afterN, rec.after = 1, func(r *drainRecord) { r.state.Held = false }
	var provisioned atomic.Int32
	d := startDrain(t, srv, id, rec, withProvision(func(context.Context, scalesetlistener.Job) error {
		provisioned.Add(1)
		return nil
	}))

	d.awaitOutcome(t, scalesetlistener.DrainNotHeld)
	require.Equal(t, 1, srv.AssignedJobCount(id), "the poll must have delivered the job, or this test shows nothing")
	assert.Zero(t, provisioned.Load())
	requireRegistered(t, srv, id, true)
}

// The last check comes right before the delete.
func TestDrain_RecordErasedJustBeforeTheDelete(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	rec := held()
	rec.state.Due = true
	rec.afterN, rec.after = 1, func(r *drainRecord) { r.state.Held = false }
	d := startDrain(t, srv, id, rec)

	d.awaitOutcome(t, scalesetlistener.DrainNotHeld)
	requireRegistered(t, srv, id, true)
}

func TestDrain_UnreadableRecordTakesNothing(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	srv.Enqueue(id)
	rec := held()
	rec.err = errors.New("apiserver down")
	d := startDrain(t, srv, id, rec)
	require.Eventually(t, func() bool { return rec.checkCount() > 5 }, 5*time.Second, 5*time.Millisecond)
	assert.Zero(t, srv.AssignedJobCount(id))
	requireRegistered(t, srv, id, true)

	rec.set(func(r *drainRecord) { r.err = nil })
	require.Eventually(t, func() bool { return srv.AssignedJobCount(id) == 1 }, 5*time.Second, 5*time.Millisecond)
	d.stop()
}

func TestDrain_StartRefusesWhatIsNotItsScaleSet(t *testing.T) {
	srv := newQuickPollServer(t)
	other := srv.AddScaleSet("other", 1)
	id := srv.AddScaleSet("linux", 1)
	_, err := newDrainListener(t, srv, other, held()).Start(context.Background())
	require.ErrorIs(t, err, scalesetlistener.ErrScaleSetRenamed)
	_, err = newDrainListener(t, srv, id+100, held()).Start(context.Background())
	require.ErrorIs(t, err, scalesetlistener.ErrScaleSetGone)

	client := newClient(t, srv)
	_, err = client.CreateSession(context.Background(), id, "someone-else")
	require.NoError(t, err)
	rec := held()
	rec.state.Due = true
	_, err = newDrainListener(t, srv, id, rec).Start(context.Background())
	var conflict *scaleset.SessionConflictError
	require.ErrorAs(t, err, &conflict)
	requireRegistered(t, srv, id, true)
	assert.Zero(t, callCount(srv, "create-scaleset"))
}

// Someone else takes the session mid-drain. The deadline must not delete under them.
func TestDrain_LostSessionNeverLeadsToADelete(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	rec := held()
	taken := &takenSession{}
	d := startDrain(t, srv, id, rec, func(c *scalesetlistener.Config) {
		c.Drain.ReadingGap = time.Hour
		c.Client = newClientVia(t, srv, func(next http.RoundTripper) http.RoundTripper {
			taken.next = next
			return taken
		})
	})
	taken.on.Store(true)
	srv.DropSession(id)
	require.Eventually(t, func() bool { return taken.refused.Load() > 1 }, 5*time.Second, time.Millisecond)
	rec.set(func(r *drainRecord) { r.state.Due = true })
	d.staysDraining(t, srv, id)
}

// takenSession refuses every session create while on, as GitHub does when another client
// holds the scale set's session.
type takenSession struct {
	next    http.RoundTripper
	on      atomic.Bool
	refused atomic.Int32
}

func (s *takenSession) RoundTrip(req *http.Request) (*http.Response, error) {
	if s.on.Load() && req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/sessions") {
		s.refused.Add(1)
		return &http.Response{StatusCode: http.StatusConflict, Body: http.NoBody, Header: http.Header{}, Request: req}, nil
	}
	return s.next.RoundTrip(req)
}

func TestDrain_ScaleSetDeletedByAnotherClient(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	d := startDrain(t, srv, id, held(), fastSessionCheck, func(c *scalesetlistener.Config) {
		c.Drain.ReadingGap = time.Hour
	})
	deleteScaleSet(t, srv, id)

	d.awaitOutcome(t, scalesetlistener.DrainGone)
	assert.Zero(t, callCount(srv, "create-scaleset"), "a drain never registers a scale set again")
}

// A delete GitHub refuses is retried, and one that answers success without effect too.
func TestDrain_RetriesADeleteThatDidNotTake(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer int
	}{{"refused", http.StatusInternalServerError}, {"ignored", http.StatusNoContent}} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newQuickPollServer(t)
			id := srv.AddScaleSet("linux", 1)
			block := &blockedDelete{answer: tc.answer}
			block.left.Store(3)
			rec := held()
			rec.state.Due = true
			d := startDrain(t, srv, id, rec, func(c *scalesetlistener.Config) {
				c.Client = newClientVia(t, srv, func(next http.RoundTripper) http.RoundTripper {
					block.next = next
					return block
				})
			})
			d.awaitOutcome(t, scalesetlistener.DrainDeadline)
			assert.Zero(t, block.left.Load())
			requireRegistered(t, srv, id, false)
		})
	}
}

var scaleSetPath = regexp.MustCompile(`/runnerscalesets/[0-9]+$`)

// blockedDelete answers the first left scale-set deletes itself.
type blockedDelete struct {
	next   http.RoundTripper
	answer int
	left   atomic.Int32
}

func (b *blockedDelete) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodDelete && scaleSetPath.MatchString(req.URL.Path) && b.left.Load() > 0 {
		b.left.Add(-1)
		return &http.Response{StatusCode: b.answer, Body: http.NoBody, Header: http.Header{}, Request: req}, nil
	}
	return b.next.RoundTrip(req)
}

func TestDrain_ConfigIsValidated(t *testing.T) {
	srv := newQuickPollServer(t)
	rec := held()
	for name, drop := range map[string]func(*scalesetlistener.DrainConfig){
		"id":     func(d *scalesetlistener.DrainConfig) { d.ScaleSetID = 0 },
		"check":  func(d *scalesetlistener.DrainConfig) { d.Check = nil },
		"reruns": func(d *scalesetlistener.DrainConfig) { d.RerunPending = nil },
	} {
		cfg := scalesetlistener.Config{
			Client: newClient(t, srv), ScaleSetName: "linux", Capacity: fixedCapacity(1),
			Provision: func(context.Context, scalesetlistener.Job) error { return nil },
			Drain: &scalesetlistener.DrainConfig{ScaleSetID: 1, Check: rec.check, RerunPending: rec.rerunPending,
				CancelRun: func(context.Context, scalesetlistener.Job) error { return nil }},
		}
		drop(cfg.Drain)
		_, err := scalesetlistener.New(cfg)
		assert.Error(t, err, name)
	}
}
