package scalesetlistener_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/actions-gateway/github-actions-gateway/agc/internal/scalesetlistener"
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
