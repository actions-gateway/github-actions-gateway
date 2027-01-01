package scalesetlistener_test

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/actions-gateway/github-actions-gateway/agc/internal/scalesetlistener"
	"github.com/actions-gateway/github-actions-gateway/scaleset/scalesetstub"
	"github.com/actions-gateway/github-actions-gateway/scaleset/scalesettest"
)

// canceller cancels runs as GitHub does: the job ends, and its slot is free again.
type canceller struct {
	srv *scalesettest.Server
	id  int

	mu   sync.Mutex
	jobs []scalesetlistener.Job
	err  error
}

func (c *canceller) cancel(_ context.Context, job scalesetlistener.Job) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return c.err
	}
	c.jobs = append(c.jobs, job)
	c.srv.CompleteAssignedJob(c.id, job.JobID, "canceled")
	return nil
}

func (c *canceller) setErr(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.err = err
}

func (c *canceller) cancelled() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var ids []string
	for _, j := range c.jobs {
		ids = append(ids, j.JobID)
	}
	return ids
}

func (c *canceller) use(cfg *scalesetlistener.Config) { cfg.Drain.CancelRun = c.cancel }

// cancelNow is a record past its deadline whose set chose Cancel.
func cancelNow() *drainRecord {
	return &drainRecord{state: scalesetlistener.DrainState{Held: true, Due: true, Cancel: true}}
}

func fullOwner(c *scalesetlistener.Config) {
	c.Capacity = fixedCapacity(0)
	c.CheckCapacity = func(context.Context) error { return scalesetlistener.ErrCapacityUnavailable }
}

func neverCompletes(srv *scalesettest.Server, id int) *recordingProvisioner {
	return &recordingProvisioner{srv: srv, scaleSetID: id, completeErr: true}
}

func TestCancel_EmptiesTheQueueWithNoRoomForAWorker(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	var want []string
	runs := map[string]string{}
	for range 2*10 + 3 {
		job := srv.Enqueue(id)
		want = append(want, job.JobID)
		runs[job.JobID] = job.OwnerName + "/" + job.RepositoryName
	}
	c := &canceller{srv: srv, id: id}
	prov := neverCompletes(srv, id)
	d := startDrain(t, srv, id, cancelNow(), withProvision(prov.provision), fullOwner, c.use)

	d.awaitOutcome(t, scalesetlistener.DrainCancelled)
	assert.ElementsMatch(t, want, c.cancelled())
	for _, j := range c.jobs {
		assert.Equal(t, runs[j.JobID], j.Owner+"/"+j.Repository)
		assert.NotEmpty(t, j.RunID)
	}
	assert.Zero(t, prov.count())
	assert.Equal(t, scalesetlistener.CancelReport{Cancelled: len(want)}, d.CancelReport())
	requireRegistered(t, srv, id, false)
}

// One job runs, one has a worker no runner has started, one is held for want of room, and
// GitHub keeps one queued because every slot is taken.
func TestCancel_LeavesOnlyTheRunningJob(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	running, idle, waiting := srv.Enqueue(id), srv.Enqueue(id), srv.Enqueue(id)
	queued := srv.Enqueue(id)
	c := &canceller{srv: srv, id: id}
	prov := neverCompletes(srv, id)
	rec, store := held(), &fakeGuardStore{}
	d := startDrain(t, srv, id, rec, withProvision(prov.provision), c.use, func(cfg *scalesetlistener.Config) {
		cfg.Capacity, cfg.Guards = fixedCapacity(3), store
		cfg.CapacityRetryInterval = time.Hour
		cfg.Started = func(context.Context, scalesetlistener.Job) error { return nil }
		cfg.CheckCapacity = func(context.Context) error {
			if prov.count() >= 2 {
				return scalesetlistener.ErrCapacityUnavailable
			}
			return nil
		}
	})
	require.Eventually(t, func() bool { return srv.AssignedJobCount(id) == 3 && prov.count() == 2 }, 5*time.Second, 5*time.Millisecond)
	require.True(t, srv.StartAssignedJob(id, running.JobID, "linux-"+running.JobID))
	require.Eventually(t, func() bool {
		for _, j := range store.saved().InFlight {
			if j.JobID == running.JobID && j.Started {
				return true
			}
		}
		return false
	}, 5*time.Second, 5*time.Millisecond)

	rec.set(func(r *drainRecord) { r.state.Due, r.state.Cancel = true, true })
	d.awaitOutcome(t, scalesetlistener.DrainCancelled)
	assert.ElementsMatch(t, []string{idle.JobID, waiting.JobID, queued.JobID}, c.cancelled())
	assert.Equal(t, 2, prov.count())
	assert.Equal(t, 1, d.Status().AssignedJobs)
}

func TestCancel_FailedCancelIsRetriedUntilTimeRunsOut(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	srv.Enqueue(id)
	refused := errors.New("403")
	c := &canceller{srv: srv, id: id, err: refused}
	rec := cancelNow()
	d := startDrain(t, srv, id, rec, c.use)
	require.Eventually(t, func() bool { return d.CancelReport().Failed == 1 }, 5*time.Second, 5*time.Millisecond)
	d.staysDraining(t, srv, id)

	rec.set(func(r *drainRecord) { r.state.Cancel = false })
	d.awaitOutcome(t, scalesetlistener.DrainDeadline)
	assert.Equal(t, scalesetlistener.CancelReport{Failed: 1, Err: refused}, d.CancelReport())
}

func TestCancel_FailedCancelThatThenSucceeds(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	job := srv.Enqueue(id)
	c := &canceller{srv: srv, id: id, err: errors.New("502")}
	d := startDrain(t, srv, id, cancelNow(), c.use)
	require.Eventually(t, func() bool { return d.CancelReport().Failed == 1 }, 5*time.Second, 5*time.Millisecond)
	c.setErr(nil)
	d.awaitOutcome(t, scalesetlistener.DrainCancelled)
	assert.Equal(t, []string{job.JobID}, c.cancelled())
	assert.Equal(t, scalesetlistener.CancelReport{Cancelled: 1}, d.CancelReport())
}

// Somebody else cancels the run this listener could not.
func TestCancel_JobThatEndsByItself(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	job := srv.Enqueue(id)
	c := &canceller{srv: srv, id: id, err: errors.New("403")}
	d := startDrain(t, srv, id, cancelNow(), c.use)
	require.Eventually(t, func() bool { return d.CancelReport().Failed == 1 }, 5*time.Second, 5*time.Millisecond)
	require.True(t, srv.CompleteAssignedJob(id, job.JobID, "canceled"))
	d.awaitOutcome(t, scalesetlistener.DrainCancelled)
	assert.Equal(t, scalesetlistener.CancelReport{}, d.CancelReport())
}

// GitHub counts a job this listener was never told of, so nothing can cancel it.
func TestCancel_UnknownAssignedJobIsNotReportedCancelled(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	srv.Enqueue(id)
	takeAndForget(t, srv, id)
	c := &canceller{srv: srv, id: id}
	rec := cancelNow()
	d := startDrain(t, srv, id, rec, c.use)
	d.staysDraining(t, srv, id)
	rec.set(func(r *drainRecord) { r.state.Cancel = false })
	d.awaitOutcome(t, scalesetlistener.DrainDeadline)
	assert.Equal(t, 1, d.Status().AssignedJobs)
}

func TestCancel_UnreadableCountsDoNotEndIt(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	srv.HideJobCounts(true)
	d := startDrain(t, srv, id, cancelNow(), (&canceller{srv: srv, id: id}).use)
	d.staysDraining(t, srv, id)
}

func TestCancel_CollisionCancelsNothing(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	srv.Enqueue(id)
	c := &canceller{srv: srv, id: id}
	rec := cancelNow()
	rec.state.KeepScaleSet = true
	d := startDrain(t, srv, id, rec, c.use)
	d.awaitOutcome(t, scalesetlistener.DrainKept)
	assert.Empty(t, c.cancelled())
}

// A job queued once the cancels have begun is cancelled too.
func TestCancel_NewArrival(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	srv.Enqueue(id)
	c := &canceller{srv: srv, id: id}
	var late atomic.Bool
	d := startDrain(t, srv, id, cancelNow(), func(cfg *scalesetlistener.Config) {
		cfg.Drain.CancelRun = func(ctx context.Context, job scalesetlistener.Job) error {
			if !late.Swap(true) {
				srv.Enqueue(id)
			}
			return c.cancel(ctx, job)
		}
	})
	d.awaitOutcome(t, scalesetlistener.DrainCancelled)
	assert.Len(t, c.cancelled(), 2)
}

// The timeout is lengthened, or the action changed, while a cancel is still failing.
func TestCancel_CalledOffServesTheJobs(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	srv.Enqueue(id)
	c := &canceller{srv: srv, id: id, err: errors.New("502")}
	prov := &recordingProvisioner{srv: srv, scaleSetID: id}
	rec := cancelNow()
	d := startDrain(t, srv, id, rec, withProvision(prov.provision), c.use, func(cfg *scalesetlistener.Config) {
		cfg.CapacityRetryInterval = 5 * time.Millisecond
	})
	require.Eventually(t, func() bool { return d.CancelReport().Failed == 1 }, 5*time.Second, 5*time.Millisecond)
	rec.set(func(r *drainRecord) { r.state.Due, r.state.Cancel = false, false })
	d.awaitOutcome(t, scalesetlistener.DrainEmptied)
	assert.Equal(t, 1, prov.count())
	assert.Empty(t, c.cancelled())
}

// startedJob is a job a listener that has since stopped saw running: GitHub still holds its
// messages, and store has its record.
func startedJob(t *testing.T, srv *scalesettest.Server, id int, store *fakeGuardStore, stopFirst bool) scalesetstub.Job {
	t.Helper()
	job := srv.Enqueue(id)
	prov := neverCompletes(srv, id)
	d := startDrain(t, srv, id, held(), withProvision(prov.provision), func(cfg *scalesetlistener.Config) {
		cfg.Guards, cfg.Capacity = store, fixedCapacity(2)
		cfg.Started = func(context.Context, scalesetlistener.Job) error { return nil }
	})
	require.Eventually(t, func() bool { return prov.count() == 1 && len(store.saved().InFlight) == 1 }, 5*time.Second, 5*time.Millisecond)
	if stopFirst {
		d.stop()
		<-d.done
	}
	require.True(t, srv.StartAssignedJob(id, job.JobID, "linux-"+job.JobID))
	if !stopFirst {
		require.Eventually(t, func() bool { return store.saved().InFlight[0].Started }, 5*time.Second, 5*time.Millisecond)
		d.stop()
		<-d.done
	}
	return job
}

// A new session is told of every job again, the running ones as assigned first.
func TestCancel_RestartLeavesARunningJob(t *testing.T) {
	for name, whileDown := range map[string]bool{"started before the restart": false, "started while the AGC was down": true} {
		t.Run(name, func(t *testing.T) {
			srv := newQuickPollServer(t)
			id := srv.AddScaleSet("linux", 1)
			store := &fakeGuardStore{}
			startedJob(t, srv, id, store, whileDown)
			waiting := srv.Enqueue(id)

			c := &canceller{srv: srv, id: id}
			d := startDrain(t, srv, id, cancelNow(), c.use, func(cfg *scalesetlistener.Config) { cfg.Guards = store })
			d.awaitOutcome(t, scalesetlistener.DrainCancelled)
			assert.Equal(t, []string{waiting.JobID}, c.cancelled())
			assert.Equal(t, 1, d.Status().AssignedJobs)
		})
	}
}

// The saved record protects a running job even where its start is not told again.
func TestCancel_SavedStartProtectsTheJob(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	job := srv.Enqueue(id)
	store := &fakeGuardStore{state: scalesetlistener.GuardState{InFlight: []scalesetlistener.InFlightJob{
		{JobID: job.JobID, Started: true, ProvisionedAt: time.Now()},
	}}}
	c := &canceller{srv: srv, id: id}
	d := startDrain(t, srv, id, cancelNow(), c.use, func(cfg *scalesetlistener.Config) { cfg.Guards = store })
	d.awaitOutcome(t, scalesetlistener.DrainCancelled)
	assert.Empty(t, c.cancelled())
}

// A session GitHub drops mid-cancel is told of every job again too, and a job may have
// started in between.
func TestCancel_ReopenedSessionIsReadBeforeAnythingIsCancelled(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	job := srv.Enqueue(id)
	c := &canceller{srv: srv, id: id, err: errors.New("502")}
	var once sync.Once
	d := startDrain(t, srv, id, cancelNow(), func(cfg *scalesetlistener.Config) {
		cfg.Drain.CancelRun = func(ctx context.Context, j scalesetlistener.Job) error {
			err := c.cancel(ctx, j)
			once.Do(func() {
				srv.DropSession(id)
				srv.StartAssignedJob(id, job.JobID, "linux-"+job.JobID)
				c.setErr(nil)
			})
			return err
		}
	})
	d.awaitOutcome(t, scalesetlistener.DrainCancelled)
	assert.Empty(t, c.cancelled())
}

// Asking for jobs before the session is read would put off its end by one poll a job.
func TestCancel_AsksForNoJobUntilTheSessionIsRead(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	srv.Enqueue(id)
	var mu sync.Mutex
	var offered []string
	h := &hooked{status: func(req *http.Request) int {
		if c := req.Header.Get("X-ScaleSetMaxCapacity"); c != "" {
			mu.Lock()
			offered = append(offered, c)
			mu.Unlock()
		}
		return 0
	}}
	c := &canceller{srv: srv, id: id}
	d := startDrain(t, srv, id, cancelNow(), withHook(t, srv, h), c.use)
	d.awaitOutcome(t, scalesetlistener.DrainCancelled)
	mu.Lock()
	defer mu.Unlock()
	require.GreaterOrEqual(t, len(offered), 2)
	assert.Equal(t, []string{"0", "10"}, offered[:2])
}

// A re-run is parked while the last poll is out.
func TestCancel_RerunParkedDuringThePoll(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	var reads atomic.Int32
	c := &canceller{srv: srv, id: id}
	d := startDrain(t, srv, id, cancelNow(), c.use, func(cfg *scalesetlistener.Config) {
		cfg.Drain.RerunPending = func(context.Context) (bool, error) { return reads.Add(1) > 1, nil }
	})
	d.staysDraining(t, srv, id)
}

// GitHub counts a job this listener was never told of, and the only start it knows is of a
// job that is over.
func TestCancel_AnOldStartDoesNotHideAnUnknownJob(t *testing.T) {
	for name, lost := range map[string]bool{"finished while the AGC was down": false, "in the saved state only": true} {
		t.Run(name, func(t *testing.T) {
			srv := newQuickPollServer(t)
			id := srv.AddScaleSet("linux", 1)
			srv.Enqueue(id)
			takeAndForget(t, srv, id)
			store := &fakeGuardStore{}
			if lost {
				store.state.InFlight = []scalesetlistener.InFlightJob{{JobID: "gone", Started: true, ProvisionedAt: time.Now()}}
			} else {
				job := startedJob(t, srv, id, store, false)
				require.True(t, srv.CompleteAssignedJob(id, job.JobID, "succeeded"))
			}
			c := &canceller{srv: srv, id: id}
			d := startDrain(t, srv, id, cancelNow(), c.use, func(cfg *scalesetlistener.Config) { cfg.Guards = store })
			d.staysDraining(t, srv, id)
		})
	}
}

// The same, for a job that finished in this session with its messages not deleted yet.
func TestCancel_AFinishedJobDoesNotHideAnUnknownJob(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	srv.Enqueue(id)
	takeAndForget(t, srv, id)
	job := srv.Enqueue(id)
	prov := neverCompletes(srv, id)
	rec, store := held(), &fakeGuardStore{}
	c := &canceller{srv: srv, id: id}
	d := startDrain(t, srv, id, rec, withProvision(prov.provision), c.use, func(cfg *scalesetlistener.Config) {
		cfg.Guards, cfg.Capacity = store, fixedCapacity(2)
		cfg.Started = func(context.Context, scalesetlistener.Job) error { return nil }
	})
	require.Eventually(t, func() bool { return len(store.saved().InFlight) == 1 }, 5*time.Second, 5*time.Millisecond)
	require.True(t, srv.StartAssignedJob(id, job.JobID, "linux-"+job.JobID))
	require.Eventually(t, func() bool { return store.saved().InFlight[0].Started }, 5*time.Second, 5*time.Millisecond)
	srv.FailDeleteMessage(http.StatusInternalServerError)
	require.True(t, srv.CompleteAssignedJob(id, job.JobID, "succeeded"))
	require.Eventually(t, func() bool { return len(store.saved().InFlight) == 0 }, 5*time.Second, 5*time.Millisecond)

	rec.set(func(r *drainRecord) { r.state.Due, r.state.Cancel = true, true })
	d.staysDraining(t, srv, id)
}

func TestCancel_TakesTenJobsAtATime(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	for range 12 {
		srv.Enqueue(id)
	}
	c := &canceller{srv: srv, id: id}
	var atFirst atomic.Int32
	d := startDrain(t, srv, id, cancelNow(), func(cfg *scalesetlistener.Config) {
		cfg.Drain.CancelRun = func(ctx context.Context, j scalesetlistener.Job) error {
			atFirst.CompareAndSwap(0, int32(srv.AssignedJobCount(id)))
			return c.cancel(ctx, j)
		}
	})
	d.awaitOutcome(t, scalesetlistener.DrainCancelled)
	assert.EqualValues(t, 10, atFirst.Load())
}

// A re-run still to be made would be a queued job once the scale set is gone.
func TestCancel_WaitsForAWaitingRerun(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	rec := cancelNow()
	rec.reruns = true
	c := &canceller{srv: srv, id: id}
	d := startDrain(t, srv, id, rec, c.use)
	d.staysDraining(t, srv, id)
	rerun := srv.Enqueue(id)
	rec.set(func(r *drainRecord) { r.reruns = false })
	d.awaitOutcome(t, scalesetlistener.DrainCancelled)
	assert.Equal(t, []string{rerun.JobID}, c.cancelled())
}

// A drain restarted while it cancels finds the job again.
func TestCancel_RestartFindsTheJobAgain(t *testing.T) {
	srv := newQuickPollServer(t)
	id := srv.AddScaleSet("linux", 1)
	job := srv.Enqueue(id)
	c := &canceller{srv: srv, id: id, err: errors.New("502")}
	store := &fakeGuardStore{}
	guards := func(cfg *scalesetlistener.Config) { cfg.Guards = store }
	d := startDrain(t, srv, id, cancelNow(), c.use, guards)
	require.Eventually(t, func() bool { return d.CancelReport().Failed == 1 }, 5*time.Second, 5*time.Millisecond)
	d.stop()
	<-d.done
	require.True(t, srv.AssignedJobCount(id) == 1)

	c.setErr(nil)
	d = startDrain(t, srv, id, cancelNow(), c.use, guards)
	d.awaitOutcome(t, scalesetlistener.DrainCancelled)
	assert.Equal(t, []string{job.JobID}, c.cancelled())
}
