package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/actions-gateway/github-actions-gateway/githubapp/heartbeat"
)

// Deferred re-runs. A disruption arm or retry class takes its slot when it fires and
// then waits in the failure ledger's pending map until GitHub has concluded the run,
// because either re-run call is refused until every job of the run has concluded. The
// pending sweep polls each waiting run and releases it into handleScaleSetEviction,
// whose reservation resumes the slot already held. A restart drops only which sets to
// sweep, so the owning reconciler hands every set to AdoptPendingReruns once per
// process. Design: docs/design/04-operational-flows.md, "Out of memory under
// right-sizing: the first retry class".

const (
	// pendingRerunMaxWait bounds how long a parked re-run waits for its run to conclude.
	// GitHub lets a run go on far longer, but by then a person has seen the failure, and
	// the cap bounds the polling at about 190 reads an entry.
	pendingRerunMaxWait = 24 * time.Hour
	// pendingRerunExpiryGrace keeps an entry in the ledger past pendingRerunMaxWait, so
	// the sweep reports its expiry before a prune on another write drops it silently.
	pendingRerunExpiryGrace = time.Hour
	// pendingRerunFinalReadWindow is how long past pendingRerunMaxWait a failed run read
	// is retried, at the poll cadence, before the entry expires: about four reads, well
	// inside pendingRerunExpiryGrace.
	pendingRerunFinalReadWindow = pendingRerunExpiryGrace / 2
)

// pendingRerun is one parked re-run, keyed by failureKey.
type pendingRerun struct {
	ExpiresAt time.Time `json:"expiresAt"`
	FiredAt   time.Time `json:"firedAt"`
	Cause     string    `json:"cause"`
	// Repository is "owner/repo", the run's address with RunID.
	Repository string `json:"repository"`
	RunID      string `json:"runID"`
	Job        string `json:"job"`
	// Disruption is the worker pod whose reservation holds the slot, so the release
	// resumes it rather than reserving another.
	Disruption string `json:"disruption"`
	// FailedAttempt is the run attempt the job failed in. A run past it has already been
	// re-run, and the entry is dropped rather than released.
	FailedAttempt int `json:"failedAttempt"`
	// Workers is every worker of the attempt this re-run was parked for, up to
	// maxMergedPerAttempt. An entry an older AGC wrote holds none, and its release re-runs
	// every failed job.
	Workers []killedWorker `json:"workers,omitempty"`
	// StartedAttempt is the attempt the entry's last accepted single-job re-run started, and
	// StartedJob the job it re-ran, by display name, for the killed worker StartedRunner,
	// which names the scale set its siblings' turn puts jobs back on. An entry with neither Workers nor
	// StartedAttempt is one an older AGC wrote.
	StartedAttempt int    `json:"startedAttempt,omitempty"`
	StartedJob     string `json:"startedJob,omitempty"`
	StartedRunner  string `json:"startedRunner,omitempty"`
	// OwnCancels names the jobs a release found GitHub had cancelled on their own account,
	// a timeout or a concurrency group's, which stay another failure while a later attempt
	// carries them.
	OwnCancels []string `json:"ownCancels,omitempty"`
	// Dependents names the red dependents the entry's releases found, which stay no other
	// failure while an attempt the entry's own call started carries them.
	Dependents []string `json:"dependents,omitempty"`
	// ForceCancelled names the jobs GAG's own force-cancel ended beside the workers', in the
	// order the siblings' turn re-runs them where another job of the run failed. It is kept
	// while every attempt since is one the entry's own calls started.
	ForceCancelled []string `json:"forceCancelled,omitempty"`
	extra          map[string]json.RawMessage
}

// releaseReadings is what a release read that the entry's next release needs.
type releaseReadings struct {
	ownCancels, dependents, forceCancelled []string
}

// siblingsKey is the disruption that re-runs the jobs GitHub cancelled beside r's last
// killed worker, once none is left. A pod's name holds no slash.
func (r *pendingRerun) siblingsKey() string { return r.Disruption + "/siblings" }

// parkRerun records r in l, reporting whether it changed l. An attempt has one entry, which
// lists every worker killed in it. A job killed again, in the attempt its own
// re-run started, takes the place of an entry left for its siblings: the attempt r's release
// starts carries the same cancelled jobs.
func parkRerun(l *rerunLedger, now time.Time, r pendingRerun) bool {
	for _, e := range l.Pending {
		if e != nil && r.FailedAttempt > 0 && e.RunID == r.RunID && e.FailedAttempt == r.FailedAttempt {
			return e.addWorkers(r.Workers)
		}
	}
	key := failureKey(r.RunID, r.Job)
	if e := l.Pending[key]; e != nil && (len(e.Workers) > 0 || e.StartedAttempt == 0) {
		return false
	}
	// The attempt it is released from carries the run's cancels, so it keeps what was read.
	for _, e := range l.Pending {
		if e != nil && e.RunID == r.RunID {
			for _, name := range e.OwnCancels {
				if !slices.Contains(r.OwnCancels, name) {
					r.OwnCancels = append(r.OwnCancels, name)
				}
			}
		}
	}
	r.FiredAt = now
	r.ExpiresAt = now.Add(pendingRerunMaxWait + pendingRerunExpiryGrace)
	l.Pending[key] = &r
	return true
}

// addWorkers lists workers in r, up to maxMergedPerAttempt. A list that is not complete
// stays that way: an entry an older AGC wrote is left without one.
func (r *pendingRerun) addWorkers(workers []killedWorker) bool {
	changed := false
	for _, w := range workers {
		if (len(r.Workers) == 0 && r.StartedAttempt == 0) || len(r.Workers) >= maxMergedPerAttempt ||
			slices.ContainsFunc(r.Workers, func(h killedWorker) bool { return h.Disruption == w.Disruption }) {
			continue
		}
		r.Workers = append(r.Workers, w)
		changed = true
	}
	return changed
}

// pendingRerunPollInterval is how long after its last read a run that has waited age
// is read again: often while it is likely to conclude soon, rarely once it has not.
func pendingRerunPollInterval(age time.Duration) time.Duration {
	switch {
	// A runner GitHub lost is concluded about 10 minutes after it was killed.
	case age < 15*time.Minute:
		return 30 * time.Second
	case age < time.Hour:
		return 2 * time.Minute
	default:
		return 10 * time.Minute
	}
}

// pendingSets is the sets the pending sweep reads, and its per-entry bookkeeping. Its
// zero value is ready to use.
type pendingSets struct {
	mu    sync.Mutex
	byKey map[types.NamespacedName]*pendingSet
	// lastRead is when each entry's run was last read, keyed by pendingEntryKey.
	lastRead map[string]time.Time
	// releasing is the runs a release is in flight for, by set and run ID: GitHub takes one
	// re-run of a run at a time.
	releasing map[string]bool
	// lost is the record each entry's last refused write gave up on while another killed job
	// was parked, keyed by pendingEntryKey. What it costs is known at the siblings' turn.
	lost map[string]lostRecord
}

// lostRecord is a single-job re-run the failure ledger could not record.
type lostRecord struct {
	job string
	err error
}

type pendingSet struct {
	target Target
	// gen counts registrations, so a sweep that read an empty ledger unregisters the set
	// only where nothing parked an entry since.
	gen int
}

func pendingEntryKey(set types.NamespacedName, key string) string {
	return set.String() + "|" + key
}

// watchPendingReruns adds target's set to the pending sweep.
func (p *Provisioner) watchPendingReruns(target Target) {
	s := &p.pendingSets
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.byKey == nil {
		s.byKey = map[types.NamespacedName]*pendingSet{}
	}
	e := s.byKey[target.Key()]
	if e == nil {
		e = &pendingSet{}
		s.byKey[target.Key()] = e
	}
	e.target = target
	e.gen++
}

// AdoptPendingReruns adds target's set to the pending sweep where its ledger holds
// parked re-runs, the abandoned runs its ledger holds waiting for capacity to the
// abandoned sweep, and the set itself to the interrupted-recovery sweep. It acts once per
// process per set: entries this process parks are added as they are parked, so the
// question is only what a previous process left. The owning reconciler calls it for every
// scale-set RunnerSet. A returned error means the ledger could not be read; the claim is
// released so the next reconcile asks again.
func (p *Provisioner) AdoptPendingReruns(ctx context.Context, target Target) error {
	key := target.Key().String()
	if !p.pendingAdoptions.claim(key) {
		return nil
	}
	l, _, err := p.readRerunLedger(ctx, target)
	if err != nil {
		p.pendingAdoptions.release(key)
		return err
	}
	if len(l.Pending) > 0 || len(l.Unstarted) > 0 {
		p.watchPendingReruns(target)
	}
	p.adoptAbandonedWaits(target, l)
	p.watchInterrupted(target)
	return nil
}

// snapshot copies the watched sets so the sweep holds no lock across a ledger read or a
// GitHub call.
func (s *pendingSets) snapshot() []pendingSet {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]pendingSet, 0, len(s.byKey))
	for _, e := range s.byKey {
		out = append(out, *e)
	}
	return out
}

// unwatch removes set unless it was registered again since the sweep read gen.
func (s *pendingSets) unwatch(set types.NamespacedName, gen int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.byKey[set]; e != nil && e.gen == gen {
		delete(s.byKey, set)
	}
}

// due reports whether entry's run should be read at now, and marks it read if so. A read
// is due at once where the last one was taken before readFrom.
func (s *pendingSets) due(entry, run string, age time.Duration, now, readFrom time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.releasing[run] {
		return false
	}
	if last, ok := s.lastRead[entry]; ok && !last.Before(readFrom) && now.Sub(last) < pendingRerunPollInterval(age) {
		return false
	}
	if s.lastRead == nil {
		s.lastRead = map[string]time.Time{}
	}
	s.lastRead[entry] = now
	return true
}

// claimRelease marks a release of run in flight, reporting whether this caller holds it.
func (s *pendingSets) claimRelease(run string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.releasing[run] {
		return false
	}
	if s.releasing == nil {
		s.releasing = map[string]bool{}
	}
	s.releasing[run] = true
	return true
}

// claimCurrent claims the release of e's run where the ledger still holds e at key as this
// turn read it. A release that finished since that read has changed or removed the entry,
// and what it left waits for the entry's next due poll.
func (p *Provisioner) claimCurrent(ctx context.Context, target Target, key string, e pendingRerun) bool {
	entry, run := pendingEntryKey(target.Key(), key), pendingEntryKey(target.Key(), e.RunID)
	if !p.pendingSets.claimRelease(run) {
		return false
	}
	l, _, err := p.readRerunLedger(ctx, target)
	if err != nil {
		p.logForKey(target.Key()).Warn("could not read the failure ledger again before releasing a parked re-run; will retry",
			"entry", key, "error", err)
		p.pendingSets.settle(entry, run, false)
		return false
	}
	r := l.Pending[key]
	if r != nil && reflect.DeepEqual(*r, e) {
		return true
	}
	p.pendingSets.settle(entry, run, r == nil)
	return false
}

// settle ends entry's turn and its claim on run. Its bookkeeping goes with the entry where
// dropped, and otherwise keeps lastRead, so the next attempt waits out the poll cadence.
func (s *pendingSets) settle(entry, run string, dropped bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.releasing, run)
	if dropped {
		delete(s.lastRead, entry)
		delete(s.lost, entry)
	}
}

// loseRecord keeps rec for entry's siblings' turn.
func (s *pendingSets) loseRecord(entry string, rec lostRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lost == nil {
		s.lost = map[string]lostRecord{}
	}
	s.lost[entry] = rec
}

// takeLostRecord returns the record kept for entry, once.
func (s *pendingSets) takeLostRecord(entry string) (lostRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.lost[entry]
	delete(s.lost, entry)
	return rec, ok
}

// sweepPendingReruns is one pass over every parked re-run of every watched set: expire
// the ones whose run is still running, or cannot be read, at pendingRerunMaxWait, drop
// the ones whose run has already been re-run past the attempt they failed in, release
// the ones whose run has concluded, and leave the rest for a later pass. It returns one
// done channel per release, closed once the release has finished and its entry is gone.
func (p *Provisioner) sweepPendingReruns(ctx context.Context) []<-chan struct{} {
	var released []<-chan struct{}
	for _, set := range p.pendingSets.snapshot() {
		heartbeat.Stamp(ctx)
		setKey := set.target.Key()
		log := p.logForKey(setKey)
		l, _, err := p.readRerunLedger(ctx, set.target)
		if err != nil {
			log.Warn("could not read the failure ledger for parked re-runs; will retry", "error", err)
			continue
		}
		released = append(released, p.sweepUnstarted(ctx, set.target, l)...)
		if len(l.Pending) == 0 && len(l.Unstarted) == 0 {
			p.pendingSets.unwatch(setKey, set.gen)
			continue
		}
		for key, e := range l.Pending {
			heartbeat.Stamp(ctx)
			if done, ok := p.sweepPendingRerun(ctx, set.target, key, *e); ok {
				released = append(released, done)
			}
		}
	}
	return released
}

// sweepPendingRerun takes one entry's turn of the sweep, returning a done channel where
// it released the entry.
func (p *Provisioner) sweepPendingRerun(ctx context.Context, target Target, key string, e pendingRerun) (<-chan struct{}, bool) {
	const tier = evictionTierScaleSet
	entry := pendingEntryKey(target.Key(), key)
	runKey := pendingEntryKey(target.Key(), e.RunID)
	log := p.logForKey(target.Key())
	now := p.nowFn()
	age := now.Sub(e.FiredAt)

	// Past pendingRerunMaxWait the entry's run is read once more at once, whatever the
	// cadence, so a run that concluded while no process swept, or since the last due read,
	// is still released. That read ends the entry unless it failed inside
	// pendingRerunFinalReadWindow, which keeps the wait bounded.
	deadline := e.FiredAt.Add(pendingRerunMaxWait)
	final := !now.Before(deadline)
	readFrom := time.Time{}
	if final {
		readFrom = deadline
	}
	if !p.pendingSets.due(entry, runKey, age, now, readFrom) {
		return nil, false
	}
	// siblings marks the turn of the jobs GitHub cancelled, with no killed worker left.
	siblings := len(e.workers()) == 0
	fail := func(reason string, err error) {
		if siblings {
			p.recordRerunFailed(target, e.Cause, reason, fmt.Sprintf("the jobs GitHub cancelled beside a job of run %s that was lost to %s were not re-run (%v); re-run the run's failed jobs by hand", e.RunID, e.Cause, err))
			return
		}
		p.recordRerunFailure(target, e.RunID, e.Cause, reason, err)
	}
	drop := func() {
		gone, _ := p.finishPendingRerun(ctx, target, key, e, nil, startedJob{}, releaseReadings{}, log)
		p.pendingSets.settle(entry, runKey, gone)
	}
	expire := func(readErr error) {
		err := fmt.Errorf("the run did not conclude within %s of the job failing", pendingRerunMaxWait)
		msg := "the run never concluded while its re-run waited; manual rerun may be required"
		if readErr != nil {
			err = fmt.Errorf("the run was not seen to conclude within %s of the job failing: the last read of it failed: %w",
				pendingRerunMaxWait, readErr)
			msg = "the run could not be read when its re-run's wait ended; manual rerun may be required"
		}
		log.Error(msg, "runID", e.RunID, "job", e.Job, "cause", e.Cause, "waited", pendingRerunMaxWait, "error", err)
		fail(rerunFailureReasonNeverConcluded, err)
		drop()
	}
	retryRead := func(err error) {
		if final && !now.Before(deadline.Add(pendingRerunFinalReadWindow)) && p.claimCurrent(ctx, target, key, e) {
			expire(err)
			return
		}
		log.Warn("could not read a parked re-run's run; will retry", "runID", e.RunID, "error", err)
	}

	owner, repo, _ := strings.Cut(e.Repository, "/")
	rctx, cancel := context.WithTimeout(ctx, evictionRecoveryAPIBudget)
	defer cancel()
	run, err := p.runConclusion(rctx, owner, repo, e.RunID)
	// Only a run that is gone ends the wait. Every other failure, a token that would not
	// mint, a rate limit, a 5xx, retries at the next poll: over a day of polling one bad
	// answer is expected, and the 24-hour expiry bounds a failure that never clears.
	switch {
	case errors.Is(err, errRunGone):
		if !p.claimCurrent(ctx, target, key, e) {
			return nil, false
		}
		log.Error("a parked re-run's run is gone at GitHub; manual rerun may be required",
			"runID", e.RunID, "cause", e.Cause, "error", err)
		fail(rerunFailureReasonAPIError, err)
		drop()
		return nil, false
	case err != nil:
		retryRead(err)
		return nil, false
	}

	// A run read that does not show the attempt the last call started is one from before it.
	concluded := run.status == runStatusCompleted && run.attempt >= e.StartedAttempt
	moved := run.attempt > e.FailedAttempt
	var jobs []workflowJobSummary
	if moved || (concluded && len(e.Workers) > 0) {
		jobs, err = p.attemptJobs(rctx, owner, repo, e.RunID, run.attempt)
		switch {
		case errors.Is(err, errRunConclusionUnreadable):
			retryRead(err)
			return nil, false
		case err != nil:
			log.Warn("could not list the latest attempt's jobs for a parked re-run", "runID", e.RunID, "error", err)
			jobs = nil
		}
	}
	workers := e.workers()
	if moved {
		workers = notReRun(workers, jobs, run)
	}
	var dependents map[int64]bool
	if concluded && e.StartedAttempt > 0 && run.attempt == e.StartedAttempt {
		before, err := p.attemptJobs(rctx, owner, repo, e.RunID, run.attempt-1)
		if errors.Is(err, errRunConclusionUnreadable) {
			retryRead(err)
			return nil, false
		}
		dependents = redDependents(e.StartedJob, run, before, jobs)
		addCarriedDependents(dependents, run, jobs, e.Dependents)
	}
	// Read only in an attempt the entry's own call started, so another's re-run drops them.
	dependentNames := namesOf(dependents, jobs)
	// The call re-runs a killed job that needs the one it names, too.
	siblings = len(workers) == 0 && e.StartedAttempt > 0 && run.attempt <= e.StartedAttempt
	switch {
	case len(workers) == 0 && !siblings:
		if !p.claimCurrent(ctx, target, key, e) {
			return nil, false
		}
		log.Info("the run was already re-run past the attempt this job failed in; the parked re-run is dropped",
			"runID", e.RunID, "runAttempt", e.FailedAttempt, "cause", e.Cause)
		drop()
		return nil, false
	case !concluded:
		if final && p.claimCurrent(ctx, target, key, e) {
			expire(nil)
		}
		return nil, false
	}

	if !p.claimCurrent(ctx, target, key, e) {
		return nil, false
	}
	scope := rerunScopeFailedJobs
	var own map[int64]bool
	ownNames := e.OwnCancels
	if run.conclusion != runConclusionSuccess {
		own, ownNames = p.ownCancels(rctx, owner, repo, e.RunID, run, jobs, workers, e.OwnCancels, log)
	}
	forced, err := p.forceCancelledLeft(rctx, target, e, run, jobs, own)
	if err != nil {
		log.Warn("could not read the failure ledger for the jobs GAG's own force-cancel ended; will retry", "runID", e.RunID, "error", err)
		p.pendingSets.settle(entry, runKey, false)
		return nil, false
	}
	// alone is the force-cancelled job a siblings' turn beside another failure re-runs.
	var alone string
	if siblings && run.conclusion != runConclusionSuccess && !onlyCancelledLeft(jobs, dependents, own) {
		alone = nextForceCancelled(forced, run, jobs)
	}
	if siblings && alone == "" && (run.conclusion == runConclusionSuccess || !onlyCancelledLeft(jobs, dependents, own)) {
		log.Info("the jobs cancelled beside a killed one are not re-run: none is left, or another job of the run failed on its own",
			"runID", e.RunID, "runAttempt", run.attempt, "cause", e.Cause)
		if run.conclusion != runConclusionSuccess && cancelledBeside(jobs, nil) {
			if rec, ok := p.pendingSets.takeLostRecord(entry); ok {
				p.reportLostRecord(target, e, rec)
			}
		}
		drop()
		return nil, false
	}
	// A full entry may not list every worker killed, and a run that succeeded is the
	// futility checks' to withhold.
	if !siblings && len(e.Workers) > 0 && len(e.Workers) < maxMergedPerAttempt && run.conclusion != runConclusionSuccess {
		if scope, workers = planJobRerun(workers, jobs, dependents, own); len(workers) == 0 {
			log.Info("no failed job of the run ran on the killed worker's runner; the parked re-run is dropped",
				"runID", e.RunID, "runAttempt", run.attempt, "job", e.Job, "cause", e.Cause)
			p.recordRerunWithheld(target, e.RunID, e.Cause, rerunWithheldReasonJobNotFound, fmt.Sprintf("worker pod for run %s was lost to %s, but no failed job of the run's attempt %d ran on that worker's runner, so there is nothing to re-run automatically; if a job was lost, find it in the run's other attempts or in another run and re-run it by hand",
				e.RunID, e.Cause, run.attempt))
			drop()
			return nil, false
		}
	}
	var ran string
	var refused bool
	var started startedJob
	d := rerunDisruption{key: e.siblingsKey(), workerRunner: e.StartedRunner, failedAttempt: run.attempt, exhausted: fmt.Sprintf("the jobs GitHub cancelled beside a job of run %s that was lost to %s are not re-run, because the auto-retry budget is exhausted; re-run the run's failed jobs by hand", e.RunID, e.Cause)}
	if alone != "" {
		// Each job's turn is a re-run of its own, so each takes a slot of its own.
		scope, d.key, d.job = rerunScopeJob, d.key+"/"+alone, alone
	}
	if !siblings {
		w := workers[0]
		d = rerunDisruption{key: w.Disruption, job: w.Job, runner: w.Runner, workerRunner: w.Runner, failedAttempt: e.FailedAttempt, with: workers[1:]}
	}
	log.Info("the run concluded; releasing its parked re-run", "runID", e.RunID, "job", d.job, "runner", d.runner,
		"cause", e.Cause, "scope", scope, "siblings", siblings, "waited", age.Round(time.Second))
	d.scope, d.onRerun = scope, func(scope string) { ran = scope }
	d.onJobStarted = func(attempt int, job string) { started = startedJob{attempt, job, d.workerRunner} }
	if !final {
		d.onRefused = func() { refused = true }
	}
	// evictionRetryDelay counts from the disruption, so a run that concluded later than it
	// is re-run at once.
	delay := max(0, p.ownerEvictionRetryDelay(ctx, target)-age)
	recovered := p.handleEviction(ctx, target, owner, repo, e.RunID, log, p.ownerMaxEvictionRetries(ctx, target), delay,
		tier, e.Cause, d)
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-recovered
		// Somebody's re-run started first, another set's or a person's. The entry waits for
		// it as it waited for the run, with the slot it holds.
		if refused {
			p.pendingSets.settle(entry, runKey, false)
			return
		}
		// A single-job re-run leaves the other workers parked, for the attempt it started,
		// and the jobs GitHub cancelled where it was the last.
		var rest []killedWorker
		if ran == rerunScopeJob && !siblings {
			rest = workers[1:]
		}
		if !cancelledBeside(jobs, workers) && len(rest) == 0 {
			started = startedJob{}
		}
		// Dropped only once the release has finished, so a restart mid-release releases
		// it again and the reservation resumes rather than reserving a second slot.
		gone, err := p.recordRelease(context.WithoutCancel(ctx), target, key, e, rest, started, releaseReadings{ownNames, dependentNames, forced}, log)
		if err != nil && started.attempt > 0 && cancelledStillWaiting(jobs, workers, run, forced, alone) {
			p.recordLost(target, entry, e, lostRecord{started.job, err}, len(rest) > 0, log)
		}
		p.pendingSets.settle(entry, runKey, gone)
	}()
	return done, true
}

// forceCancelledLeft returns the names of the jobs GAG's own force-cancel ended that e's
// siblings' turn may re-run alone: those of run's latest attempt, where GAG cancelled that
// one, or the ones e holds, where its own call started the attempt.
func (p *Provisioner) forceCancelledLeft(ctx context.Context, target Target, e pendingRerun, run runState, jobs []workflowJobSummary, own map[int64]bool) ([]string, error) {
	if len(cancelledNames(jobs)) == 0 {
		return nil, nil
	}
	l, _, err := p.readRerunLedger(ctx, target)
	if err != nil {
		return nil, err
	}
	r := l.Reruns[e.RunID]
	switch {
	case r != nil && r.SelfCancelledAttempt == run.attempt:
		return forceCancelled(r, run, jobs, own), nil
	case run.attempt == e.StartedAttempt:
		return e.ForceCancelled, nil
	}
	return nil, nil
}

// ownerEvictionRetryDelay reads the owner's evictionRetryDelay from its live spec, zero
// where the owner cannot be read.
func (p *Provisioner) ownerEvictionRetryDelay(ctx context.Context, target Target) time.Duration {
	if _, delay, ok := target.EvictionRetries(ctx); ok {
		return delay
	}
	return 0
}

// workers is every worker r was parked for that it names. An entry an older AGC wrote
// names one, and may have been parked for others.
func (r *pendingRerun) workers() []killedWorker {
	if len(r.Workers) > 0 || r.StartedAttempt > 0 {
		return r.Workers
	}
	return []killedWorker{{Job: r.Job, Disruption: r.Disruption}}
}

// notReRun returns the workers whose jobs run, an attempt past the one they failed in, did
// not re-run. One whose answer a later poll could change is kept; any other unknown is not,
// since a second re-run of one attempt is the worse outcome.
func notReRun(workers []killedWorker, jobs []workflowJobSummary, run runState) []killedWorker {
	return slices.DeleteFunc(slices.Clone(workers), func(w killedWorker) bool {
		verdict, err := jobRerunIn(jobs, run, rerunDisruption{job: w.Job, runner: w.Runner})
		return verdict != jobNotRerun && !errors.Is(err, errRunConclusionUnreadable)
	})
}

// cancelledStillWaiting reports whether the single-job re-run of a killed worker's job, or of
// the force-cancelled job alone, leaves a cancelled job for a later turn.
func cancelledStillWaiting(jobs []workflowJobSummary, workers []killedWorker, run runState, forced []string, alone string) bool {
	if alone == "" {
		return cancelledBeside(jobs, workers)
	}
	others := slices.DeleteFunc(slices.Clone(forced), func(name string) bool { return name == alone })
	return nextForceCancelled(others, run, jobs) != ""
}

// recordLost reports rec, or keeps it for entry's siblings' turn where another killed job is
// parked: that job's own re-run can bring the turn back.
func (p *Provisioner) recordLost(target Target, entry string, e pendingRerun, rec lostRecord, parked bool, log *slog.Logger) {
	log.Error("could not record a parked re-run's single-job re-run in the failure ledger, so the jobs cancelled beside it may not be re-run; manual rerun may be required",
		"runID", e.RunID, "job", rec.job, "cause", e.Cause, "error", rec.err)
	if parked {
		p.pendingSets.loseRecord(entry, rec)
		return
	}
	p.reportLostRecord(target, e, rec)
}

func (p *Provisioner) reportLostRecord(target Target, e pendingRerun, rec lostRecord) {
	p.recordRerunFailed(target, e.Cause, rerunFailureReasonBudgetUnrecorded, fmt.Sprintf("job %q of run %s was re-run after %s, but the failure ledger could not record it (%v), so the jobs cancelled beside it are not re-run; re-run the run's failed jobs by hand once it concludes", rec.job, e.RunID, e.Cause, rec.err))
}

// recordRelease is finishPendingRerun, asked again until the single-job re-run started is
// recorded: unrecorded, it reads as somebody else's at the next sweep, which then drops the
// jobs cancelled beside the killed one. A write that times out is repeated without limit, one
// refused is repeated for rerunWindow, and one the ledger itself refuses is not repeated. The
// returned error is the one it gave up on.
func (p *Provisioner) recordRelease(ctx context.Context, target Target, key string, e pendingRerun, rest []killedWorker, started startedJob, read releaseReadings, log *slog.Logger) (gone bool, err error) {
	var window <-chan time.Time
	closed := false
	for {
		gone, err = p.finishPendingRerun(ctx, target, key, e, rest, started, read, log)
		if err == nil {
			return gone, nil
		}
		if !errors.Is(err, errLedgerTimedOut) {
			// With nothing started, the next sweep settles the entry.
			if closed || started.attempt == 0 || errors.Is(err, errRerunLedgerFull) || errors.Is(err, errRerunLedgerReadOnly) {
				return gone, err
			}
			if window == nil {
				c, stop := p.startRerunWindow()
				defer stop()
				window = c
			}
		}
		select {
		case <-window:
			closed = true
		case <-p.rerunRetryTick():
		}
	}
}

// finishPendingRerun leaves rest parked of the entry at key, e as its turn read it, and
// records the single-job re-run started and what the turn read. It deletes the entry where
// rest is empty and started is zero, reporting whether the entry is gone. A call that
// failed can be repeated: the entry ends the same whether or not that call was recorded.
func (p *Provisioner) finishPendingRerun(ctx context.Context, target Target, key string, e pendingRerun, rest []killedWorker, started startedJob, read releaseReadings, log *slog.Logger) (gone bool, err error) {
	err = p.updateRerunLedger(ctx, target, func(l *rerunLedger, _ time.Time) bool {
		r := l.Pending[key]
		if gone = r == nil || r.Disruption != e.Disruption; gone {
			return false
		}
		if started.attempt > 0 && r.StartedAttempt == started.attempt {
			// Recorded by a write whose answer was an error.
			return false
		}
		if gone = len(rest) == 0 && started.attempt == 0; gone {
			delete(l.Pending, key)
			return true
		}
		// A worker killed since e was read keeps its place.
		left := slices.Clone(rest)
		for _, w := range r.Workers {
			if !slices.ContainsFunc(e.Workers, func(o killedWorker) bool { return o.Disruption == w.Disruption }) {
				left = append(left, w)
			}
		}
		r.Workers = left
		if len(left) > 0 {
			r.Job, r.Disruption = left[0].Job, left[0].Disruption
		}
		if started.attempt > 0 {
			r.StartedAttempt, r.StartedJob, r.StartedRunner = started.attempt, started.job, started.runner
		}
		r.OwnCancels, r.Dependents, r.ForceCancelled = read.ownCancels, read.dependents, read.forceCancelled
		return true
	})
	if err != nil {
		log.Warn("could not update a parked re-run in the failure ledger after its turn; will retry",
			"entry", key, "error", err)
		return false, err
	}
	return gone, nil
}
