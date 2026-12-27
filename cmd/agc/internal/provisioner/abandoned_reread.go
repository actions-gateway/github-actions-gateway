package provisioner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
)

// Re-reading an abandoned job's run that GitHub did not answer for. See
// docs/design/04-operational-flows.md, "A run GitHub did not answer for".

// abandonedRereads is how many more times an abandoned job's run is read after a read of it
// or of its jobs fails, one rerunRetryTick apart.
const abandonedRereads = 4

// readAbandonedRun is readAbandonedAttempt, repeated while GitHub does not answer. reread
// reports that it took more than one read, so what was true when the worker was lost may no
// longer be (stillAbandoned). A job with no name is read once, since nothing then tells it
// from the run's other jobs.
func (p *Provisioner) readAbandonedRun(ctx context.Context, target Target, owner, repo, runID, job string, log *slog.Logger) (a abandonedAttempt, reread bool, err error) {
	for n := 0; ; n++ {
		rctx, cancel := context.WithTimeout(ctx, abandonedForceCancelTimeout)
		a, err = p.readAbandonedAttempt(rctx, target, owner, repo, runID)
		cancel()
		if err == nil || job == "" || n == abandonedRereads || !errors.Is(err, errRunConclusionUnreadable) {
			return a, n > 0, err
		}
		log.Warn("could not read the abandoned job's run or its jobs; will read them again before deciding whether to force-cancel",
			"runID", runID, "read", n+1, "rereadsLeft", abandonedRereads-n, "retryInterval", p.rerunRetryInterval(), "error", err)
		<-p.rerunRetryTick()
	}
}

// stillAbandoned reports whether d's job, whose run was only read after a failed read, is
// still one nothing will run, so that force-cancelling the run ends no work that has begun
// since the worker was lost. Where it is not, or cannot be told, it says so and the run is
// left alone.
func (p *Provisioner) stillAbandoned(ctx context.Context, target Target, runID string, a abandonedAttempt, d rerunDisruption, log *slog.Logger) bool {
	leave := func(why string) bool {
		leaveMovedOn(log, runID, a, d, why)
		return false
	}
	unknown := func(format string, args ...any) bool {
		p.withholdForUnreadRun(target, runID, fmt.Errorf(format, args...), log)
		return false
	}
	// A deleted set answers false, and none of its workers would come back to release the
	// re-run.
	retries, _, ok := target.EvictionRetries(ctx)
	if !ok {
		return unknown("the set's maxEvictionRetries could not be read")
	}
	if retries <= 0 {
		p.withholdForRetriesDisabled(target, runID, log)
		return false
	}
	workers, err := p.liveScaleSetWorkers(ctx, target)
	if err != nil {
		return unknown("%w", err)
	}
	switch {
	// The lost job's own start is asked before runStartedOnSet, which would report it as
	// another job of the run.
	case workers.startedElsewhere(target.Key().Name, d.key):
		return leave("another worker of the set started it")
	case workers.idlePods[d.key] || workers.started[d.key] != "":
		return leave("GitHub offered the job again and a new worker was created for it")
	case d.placed && workers.idleBesides(d.key):
		return leave("an idle worker of the set can take the job")
	case p.runStartedOnSet(ctx, target, workers, runID, log):
		p.withholdForRunningJob(target, runID, "", log)
		return false
	case a.run.attempt > 1 && (a.run.startedAt.IsZero() || d.assignedAt.IsZero()):
		return unknown("cannot tell whether run attempt %d started after the worker was lost", a.run.attempt)
	case attemptMoved(a.run, d):
		return leave("the run was re-run")
	case a.cancelledByGAG():
		return true
	case a.run.status == runStatusCompleted:
		return leave("the run concluded")
	case jobsNamed(a.jobs, d.job) != 1:
		return unknown("run attempt %d lists %d jobs named %q", a.run.attempt, jobsNamed(a.jobs, d.job), d.job)
	}
	return true
}

// pickedUp reports whether the attempt lists one job of the name and it no longer waits for
// a runner.
func (a abandonedAttempt) pickedUp(job string) bool {
	return jobsNamed(a.jobs, job) == 1 && slices.ContainsFunc(a.jobs, func(j workflowJobSummary) bool {
		return j.Name == job && (j.Status != jobStatusQueued || j.RunnerName != "")
	})
}

// leaveMovedOn logs why a run that was only read after a failed read is not force-cancelled.
func leaveMovedOn(log *slog.Logger, runID string, a abandonedAttempt, d rerunDisruption, why string) {
	log.Info("the abandoned job no longer waits for the worker it lost, as seen once its run could be read; not force-cancelling",
		"runID", runID, "runAttempt", a.run.attempt, "job", d.job, "reason", why)
}
