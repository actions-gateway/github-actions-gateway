package provisioner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	neturl "net/url"
	"time"

	"github.com/actions-gateway/github-actions-gateway/githubapp"
)

// abandonedForceCancelTimeout bounds the single force-cancel POST. The call is on
// the provision goroutine's return path — deliberately: the cancelled conclusion is
// what unpins the acquired job's runner record (deleting it answers 422 "currently
// running a job" until the run concludes), so the recycle that follows this return
// must not race it.
const abandonedForceCancelTimeout = 30 * time.Second

// forceCancelAbandonedRun force-cancels the run of an acquired-but-never-run job, which
// nothing else will ever report, and registers it for automatic re-run once the owner
// can place a worker pod again. It is a standalone REST force-cancel with no prior
// plain cancel. Both tiers run the same call.
//
// Best-effort: on an unknown identity or a refused call GitHub's unstarted-job timeout
// remains the backstop, so every outcome is logged and counted, none returned.
//
// On the scale-set tier the run and its attempt's jobs are read, and the attempt recorded
// in the owner's failure ledger as GAG's own cancel, before cancelling. A failed read is
// tried again for abandonedRereads ticks, which this call blocks for, then withholds the
// cancel as run_unread, since an unseen job of the run may be running. A
// failed ledger write does not: every later scale-set check, this arm's own re-run
// included, then reads the cancel as a user's and withholds the re-run, the safe
// direction. A run the read finds already cancelled on an attempt the ledger does not
// hold as GAG's is withheld as run_cancelled, and one with a job in progress on a runner
// as job_running; neither is cancelled. A set whose maxEvictionRetries is 0 is withheld
// as retries_disabled before any call: nothing would re-run the jobs a force-cancel
// ends. d names the abandoned worker to the ledger, and is ignored on the classic tier.
//
// Design: docs/design/04-operational-flows.md, "Stuck-Pending Worker Pod".
func (p *Provisioner) forceCancelAbandonedRun(ctx context.Context, target Target, owner, repo, runID, tier string, log *slog.Logger, d rerunDisruption) {
	outcome := "cancelled"
	if owner == "" || repo == "" || runID == "" || runID == "0" {
		log.Warn("run identity unknown; cannot force-cancel the abandoned job's run; GitHub cancels it at its ~15-minute unstarted-job timeout")
		outcome = "identity_unknown"
	} else {
		if p.ownerMaxEvictionRetries(ctx, target) <= 0 {
			p.withholdForRetriesDisabled(target, runID, log)
			return
		}
		var recorded *abandonedAttempt
		if tier == evictionTierScaleSet {
			a, reread, err := p.readAbandonedRun(ctx, target, owner, repo, runID, d.job, log)
			if err != nil {
				p.withholdForUnreadRun(target, runID, err, log)
				return
			}
			if reread && a.pickedUp(d.job) {
				leaveMovedOn(log, runID, a, d, "the job is no longer queued")
				return
			}
			if a.running != "" {
				p.withholdForRunningJob(target, runID, a.running, log)
				return
			}
			if a.cancelledElsewhere {
				// Recording this attempt as GAG's would turn that cancel into one the
				// run_cancelled check re-runs. No force-cancel, no re-run, and no
				// force-cancel outcome: the withhold is counted instead.
				p.recordRerunWithheld(target, runID, recoveryCauseAbandoned, rerunWithheldReasonRunCancelled,
					runCancelledMessage(runID, recoveryCauseAbandoned))
				log.Info("the abandoned job's run was already cancelled, and not by GAG; not force-cancelling or re-running it",
					"runID", runID, "runAttempt", a.run.attempt)
				return
			}
			if reread && !p.stillAbandoned(ctx, target, runID, a, d, log) {
				return
			}
			// Its own deadline, so a slow ledger write cannot spend the cancel's.
			lctx, lcancel := context.WithTimeout(ctx, abandonedForceCancelTimeout)
			if err := p.recordSelfCancel(lctx, target, runID, a.run.attempt); err != nil {
				log.Warn("could not record GAG's own force-cancel in the failure ledger; force-cancelling anyway, so the cancel may read as a user's",
					"runID", runID, "runAttempt", a.run.attempt, "error", err)
			}
			lcancel()
			d.failedAttempt = a.run.attempt
			recorded = &a
		}
		cctx, cancel := context.WithTimeout(ctx, abandonedForceCancelTimeout)
		err := p.forceCancelRun(cctx, owner, repo, runID)
		cancel()
		if recorded != nil {
			lctx, lcancel := context.WithTimeout(ctx, abandonedForceCancelTimeout)
			if lerr := p.settleSelfCancel(lctx, target, runID, *recorded, err == nil); lerr != nil {
				log.Warn("could not record in the failure ledger whether GitHub accepted GAG's force-cancel; the jobs it ended may be left for a manual re-run, and where it was refused a later cancel by somebody else may read as GAG's",
					"runID", runID, "runAttempt", recorded.run.attempt, "accepted", err == nil, "error", lerr)
			}
			lcancel()
		}
		if err != nil {
			outcome = "error"
			log.Warn("force-cancel of the abandoned job's run failed; GitHub cancels it at its ~15-minute unstarted-job timeout",
				"runID", runID, "error", err)
		} else {
			log.Info("force-cancelled the abandoned job's run: the worker was removed before it ran and nothing will ever report the job",
				"runID", runID)
			// Only this outcome is re-runnable: the cancelled conclusion is the state
			// rerun-failed-jobs was measured to accept, and it is the one outcome in
			// which we know the run concluded at all (abandoned_rerun.go).
			p.registerAbandonedRerun(ctx, target, owner, repo, runID, tier, d, log)
		}
	}
	if p.Metrics != nil {
		key := target.Key()
		p.Metrics.AbandonedRunForceCancels.WithLabelValues(key.Namespace, key.Name, outcome).Inc()
	}
}

// abandonedAttempt is what readAbandonedAttempt read of an abandoned job's run.
type abandonedAttempt struct {
	run runState
	// cancelledElsewhere reports a run already concluded cancelled on an attempt the ledger
	// does not hold as GAG's: a user's cancel, a concurrency group's, or GitHub's
	// unstarted-job timeout.
	cancelledElsewhere bool
	// running names a job of the attempt that is running on a runner, "" where none is.
	running string
	// jobs is the attempt's jobs as listed before the force-cancel, nil where the run had
	// concluded.
	jobs []workflowJobSummary
	// earlier is the attempt the ledger held as GAG's when the run was read.
	earlier int
}

// cancelledByGAG reports a run that concluded cancelled by GAG's own force-cancel, made for
// another abandoned job of it.
func (a abandonedAttempt) cancelledByGAG() bool {
	return a.run.status == runStatusCompleted && a.run.conclusion == runConclusionCancelled && a.earlier == a.run.attempt
}

// readAbandonedAttempt reads the run's latest attempt and, where it has not concluded, its
// jobs. The error reports a read that failed, and wraps errRunConclusionUnreadable where a
// later one could answer.
func (p *Provisioner) readAbandonedAttempt(ctx context.Context, target Target, owner, repo, runID string) (abandonedAttempt, error) {
	run, err := p.runConclusion(ctx, owner, repo, runID)
	if err != nil {
		return abandonedAttempt{}, fmt.Errorf("read the run: %w", err)
	}
	if run.attempt == 0 {
		return abandonedAttempt{}, errors.New("read the run: no run_attempt in the answer")
	}
	a := abandonedAttempt{run: run, earlier: p.selfCancelledAttempt(ctx, target, runID)}
	if run.status == runStatusCompleted {
		a.cancelledElsewhere = run.conclusion == runConclusionCancelled && !a.cancelledByGAG()
		return a, nil
	}
	if a.jobs, err = p.attemptJobs(ctx, owner, repo, runID, run.attempt); err != nil {
		return a, fmt.Errorf("list the jobs of run attempt %d: %w", run.attempt, err)
	}
	a.running = runningJob(a.jobs)
	return a, nil
}

// rerunWithheldReasonJobRunning is the EvictionRerunWithheld reason for an abandoned job
// whose run has another job running: a force-cancel ends every unfinished job of the run,
// on any runner, so the run is left alone.
const rerunWithheldReasonJobRunning = "job_running"

// rerunWithheldReasonRunUnread is the EvictionRerunWithheld reason for an abandoned job
// whose run or jobs list could not be read, so a running job of it may be unseen.
const rerunWithheldReasonRunUnread = "run_unread"

// runningJob returns the name of a listed job that is running on a runner, "" where none
// is. An abandoned job is not one: it is listed queued, with no runner.
func runningJob(jobs []workflowJobSummary) string {
	for _, j := range jobs {
		if j.Status == jobStatusInProgress && j.RunnerName != "" {
			return j.Name
		}
	}
	return ""
}

// withholdForRunningJob surfaces an abandoned job whose run is not force-cancelled because
// job, another job of it, is running. job is "" where the set's own workers showed it.
func (p *Provisioner) withholdForRunningJob(target Target, runID, job string, log *slog.Logger) {
	log.Info("another job of the abandoned job's run is running, and a force-cancel would end it; not force-cancelling or re-running the run",
		"runID", runID, "runningJob", job)
	which := "another job of the run"
	if job != "" {
		which = fmt.Sprintf("job %q of the run", job)
	}
	p.recordRerunWithheld(target, runID, recoveryCauseAbandoned, rerunWithheldReasonJobRunning,
		fmt.Sprintf("a worker pod for run %s was removed before it ran, and %s is running, so the run is not force-cancelled: that would end every unfinished job of it. The job left without a worker stays queued for GitHub to offer again", runID, which))
}

// withholdForUnreadRun surfaces an abandoned job whose run is not force-cancelled because
// the run or its jobs could not be read.
func (p *Provisioner) withholdForUnreadRun(target Target, runID string, err error, log *slog.Logger) {
	log.Warn("could not read the abandoned job's run or its jobs, so a job of it may be running unseen; not force-cancelling or re-running the run",
		"runID", runID, "error", err)
	p.recordRerunWithheld(target, runID, recoveryCauseAbandoned, rerunWithheldReasonRunUnread,
		fmt.Sprintf("a worker pod for run %s was removed before it ran, and the run or its jobs could not be read, so the run is not force-cancelled: that would end every unfinished job of it, including any running where GAG cannot see. The job left without a worker stays queued for GitHub to offer again", runID))
}

// withholdForRetriesDisabled surfaces an abandoned job whose run is not force-cancelled
// because its set's maxEvictionRetries is 0.
func (p *Provisioner) withholdForRetriesDisabled(target Target, runID string, log *slog.Logger) {
	log.Info("automatic re-runs are off on this set, so the abandoned job's run is not force-cancelled; the job stays queued",
		"runID", runID)
	p.recordRerunWithheld(target, runID, recoveryCauseAbandoned, rerunWithheldReasonRetriesDisabled,
		fmt.Sprintf("a worker pod for run %s was removed before it ran, and automatic re-runs are turned off on this set (maxEvictionRetries is 0), so the run is not force-cancelled: that would end every unfinished job of it and nothing would re-run them. The job left without a worker stays queued for GitHub to offer again", runID))
}

// forceCancelRun calls POST /repos/{owner}/{repo}/actions/runs/{run_id}/force-cancel.
// GitHub answers 202 Accepted. The guards mirror rerunFailedJobs.
func (p *Provisioner) forceCancelRun(ctx context.Context, owner, repo, runID string) error {
	if !repoSegmentRE.MatchString(owner) || !repoSegmentRE.MatchString(repo) {
		return fmt.Errorf("invalid owner/repo characters: %q/%q", owner, repo)
	}
	if p.TokenFunc == nil {
		return fmt.Errorf("TokenFunc is not configured")
	}
	token, err := p.TokenFunc(ctx)
	if err != nil {
		return fmt.Errorf("get installation token: %w", err)
	}
	// No silent default: refusing to guess an endpoint keeps the installation
	// token from being posted to a host that never issued it (see GitHubAPIURL).
	if p.GitHubAPIURL == "" {
		return fmt.Errorf("GitHubAPIURL is not configured; refusing to guess an endpoint for the force-cancel call")
	}
	apiURL := fmt.Sprintf("%s/repos/%s/%s/actions/runs/%s/force-cancel",
		p.GitHubAPIURL,
		neturl.PathEscape(owner),
		neturl.PathEscape(repo),
		neturl.PathEscape(runID))

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL, nil)
	if err != nil {
		return fmt.Errorf("build force-cancel request: %w", err)
	}
	req.Header.Set("Authorization", "token "+token)
	req.Header.Set("Accept", "application/vnd.github+json")

	hc := p.HTTPClient
	if hc == nil {
		hc = defaultProvisionerClient()
	}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("force-cancel API call: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("force-cancel API returned %d: %s", resp.StatusCode, githubapp.SanitizeBody(bytes.TrimSpace(body), 512))
	}
	return nil
}
