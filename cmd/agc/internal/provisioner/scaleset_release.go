package provisioner

import (
	"cmp"
	"context"
	"errors"
	"fmt"
)

// Re-runs of jobs whose scale set the owner has given up. A re-run puts a job back on its
// old label, so it holds the name while it waits and is not made once the name is released.
// See docs/design/05-security.md § Cross-tenant job acquisition via a shared scale-set name.

// ScaleSetHolder is implemented by a Target that can say whether its owner still holds the
// scale set that minted a runner's name.
type ScaleSetHolder interface {
	// HoldsScaleSetOf reports false only where the owner is known to have released it.
	HoldsScaleSetOf(ctx context.Context, runner string) (bool, error)
}

// rerunWithheldReasonScaleSetReleased is the reason label for a re-run withheld because
// the owner no longer holds the job's scale-set name.
const rerunWithheldReasonScaleSetReleased = "scale_set_released"

var errScaleSetReleased = errors.New("the owner has released the job's scale-set name")

func scaleSetReleasedMessage(runID, cause string) string {
	return fmt.Sprintf("the job of run %s lost to %s was not re-run: this RunnerSet has given up the scale-set name the job ran under, and a re-run could reach another tenant's runners; re-run it by hand if that name is still yours", runID, cause)
}

// scaleSetStillHeld returns errScaleSetReleased where target has released the scale set
// a job that d's re-run takes ran on. An answer that cannot be read is retried like an unreadable run.
func (p *Provisioner) scaleSetStillHeld(ctx context.Context, target Target, d rerunDisruption) error {
	holder, ok := target.(ScaleSetHolder)
	if !ok {
		return nil
	}
	runners := []string{cmp.Or(d.runner, d.workerRunner)}
	if d.scope != rerunScopeJob {
		for _, w := range d.with {
			runners = append(runners, w.Runner)
		}
	}
	for _, runner := range runners {
		if runner == "" {
			continue
		}
		held, err := holder.HoldsScaleSetOf(ctx, runner)
		switch {
		case err != nil:
			return fmt.Errorf("%w: read which scale sets the owner holds: %w", errRunConclusionUnreadable, err)
		case !held:
			return errScaleSetReleased
		}
	}
	return nil
}

// RerunPending reports whether a job that ran on a runner mine accepts is waiting to be
// re-run, or its recovery has not ended. mine is asked about "" where the runner is not
// recorded.
func (p *Provisioner) RerunPending(ctx context.Context, target Target, mine func(runner string) bool) (bool, error) {
	claims, err := p.readRecoveryClaims(ctx, target)
	if err != nil {
		return false, err
	}
	for _, c := range claims.Claims {
		if c.Worker != nil && mine(c.Worker.Runner) {
			return true, nil
		}
	}
	// After the claims, since a claim ends once the ledger holds its recovery.
	l, _, err := p.readRerunLedger(ctx, target)
	if err != nil {
		return false, err
	}
	for _, e := range l.Pending {
		if e == nil {
			continue
		}
		if len(e.Workers) == 0 && mine(e.StartedRunner) {
			return true, nil
		}
		for _, w := range e.Workers {
			if mine(w.Runner) {
				return true, nil
			}
		}
	}
	for runner := range l.Unstarted {
		if mine(runner) {
			return true, nil
		}
	}
	for _, w := range l.Abandoned {
		if w != nil && mine(w.Runner) {
			return true, nil
		}
	}
	// A wait the ledger refused is held in this process alone.
	p.abandonedRerunsMu.Lock()
	defer p.abandonedRerunsMu.Unlock()
	for key, e := range p.abandonedReruns {
		if key.owner == target.Key() && mine(e.disruption.workerRunner) {
			return true, nil
		}
	}
	return false, nil
}

// CancelLeftJob force-cancels the run of job, which has not started and whose scale set is
// being given up. The cancel stays out of the failure ledger, so recovery reads it as
// somebody's own and re-runs nothing. A run that is already over is a success.
func (p *Provisioner) CancelLeftJob(ctx context.Context, target Target, job ScaleSetJob) error {
	if job.Owner == "" || job.Repository == "" || job.RunID == "" || job.RunID == "0" {
		return errors.New("its assignment names no run")
	}
	run, err := p.runConclusion(ctx, job.Owner, job.Repository, job.RunID)
	if err != nil {
		return fmt.Errorf("read run %s: %w", job.RunID, err)
	}
	if run.status == runStatusCompleted {
		return nil
	}
	if err := p.forceCancelRun(ctx, job.Owner, job.Repository, job.RunID); err != nil {
		// GitHub refuses a cancel of a run that ended since it was read.
		if run, rerr := p.runConclusion(ctx, job.Owner, job.Repository, job.RunID); rerr == nil && run.status == runStatusCompleted {
			return nil
		}
		return fmt.Errorf("force-cancel run %s: %w", job.RunID, err)
	}
	p.logForKey(target.Key()).Info("force-cancelled the run of a job left on a scale set at its drain deadline",
		"repository", job.Owner+"/"+job.Repository, "runID", job.RunID, "jobID", job.JobID)
	return nil
}
