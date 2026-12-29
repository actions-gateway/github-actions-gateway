package scalesetlistener

import (
	"context"

	"github.com/actions-gateway/github-actions-gateway/githubapp/heartbeat"
	"github.com/actions-gateway/github-actions-gateway/scaleset"
)

// cancelSlots is how many jobs more than GitHub counts a cancelling drain offers to take.
// Only an assignment names a job's run, so each queued job has to be delivered first.
const cancelSlots = 10

// CancelReport is what a drain that cancels at its deadline has done so far.
type CancelReport struct {
	// Cancelled is how many jobs had their run cancelled, or found it over.
	Cancelled int
	// Failed is how many jobs' runs could not be cancelled, and Err why the last was not.
	Failed int
	Err    error
}

// CancelReport returns the progress of the cancels, zero for a drain that makes none.
func (l *Listener) CancelReport() CancelReport {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.cancelReport
}

// advanceCancel cancels the run of every job of the scale set that has not started, and
// deletes the scale set once a poll offering more slots than it has jobs delivers nothing.
// A job already running does not hold it.
func (l *Listener) advanceCancel(ctx context.Context, ssID int, sess *scaleset.RunnerScaleSetSession) drainStep {
	l.drain.cancelling = true
	if l.cancelWaiting(ctx) > 0 {
		l.drain.unanswered = false
	}
	assigned, known := l.countAssigned(ctx, ssID)
	l.drain.slots = assigned + cancelSlots
	if l.drain.unanswered && known && assigned <= l.runningJobs() {
		return l.deleteDrained(ctx, ssID, sess, DrainCancelled)
	}
	return drainPoll
}

// cancelWaiting cancels the run of each job known not to have started, and returns how many
// it tried. One that fails is tried again on the next call.
func (l *Listener) cancelWaiting(ctx context.Context) int {
	if l.toCancel == nil {
		l.toCancel, l.cancelled = map[string]scaleset.JobMessage{}, map[string]bool{}
	}
	for id, d := range l.deferred {
		l.toCancel[id] = d.job
	}
	waiting := map[string]Job{}
	for id := range l.toCancel {
		l.resolveDeferred(id)
	}
	l.mu.Lock()
	for id, aj := range l.toCancel {
		if l.completed[id] {
			delete(l.toCancel, id)
			continue
		}
		waiting[id] = jobOf(aj)
	}
	for id, j := range l.inFlight {
		if !j.Started && !l.cancelled[id] {
			waiting[id] = Job{JobID: id, Owner: j.Owner, Repository: j.Repository, RunID: j.RunID}
		}
	}
	l.cancelReport.Failed, l.cancelReport.Err = 0, nil
	l.mu.Unlock()

	tried := 0
	for id, job := range waiting {
		if ctx.Err() != nil {
			break
		}
		heartbeat.Stamp(ctx)
		tried++
		err := l.cfg.Drain.CancelRun(ctx, job)
		if err != nil {
			l.log.Warn("scaleset: could not cancel the run of a job left past the drain deadline; retrying",
				"scaleSet", l.cfg.ScaleSetName, "jobID", id, "runID", job.RunID, "err", err)
			l.mu.Lock()
			l.cancelReport.Failed++
			l.cancelReport.Err = err
			l.mu.Unlock()
			continue
		}
		// GitHub reports the job's end as it does for a run somebody else cancels.
		delete(l.toCancel, id)
		l.mu.Lock()
		l.cancelled[id] = true
		l.cancelReport.Cancelled++
		l.mu.Unlock()
	}
	return tried
}

// stopCancelling goes back to serving the scale set, for a deadline that was moved or an
// action that was changed. The jobs not cancelled yet get workers after all.
func (l *Listener) stopCancelling() {
	l.drain = drainProgress{}
	for id, aj := range l.toCancel {
		delete(l.toCancel, id)
		l.deferJob(aj, DeferReasonCeiling)
	}
}

// runningJobs is how many jobs of the scale set a runner has started and not finished.
func (l *Listener) runningJobs() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, j := range l.inFlight {
		if j.Started {
			n++
		}
	}
	return n
}

func jobOf(aj scaleset.JobMessage) Job {
	owner, repo, runID, _ := aj.RunIdentity()
	return Job{JobID: aj.JobID, Owner: owner, Repository: repo, RunID: runID, JobName: aj.JobDisplayName, EventName: aj.EventName}
}
