package provisioner

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/actions-gateway/github-actions-gateway/githubapp/heartbeat"
)

const (
	// defaultAbandonedRerunWaitWindow bounds how long a force-cancelled abandoned run
	// waits for capacity to return before its recovery is given up on. Capacity may
	// never return: the group can go idle, and pendingPodDeadline also reaps a pod no
	// amount of waiting will place (an unpullable image, a constraint no node
	// satisfies). Thirty minutes is well past the pod-scheduling timescales the
	// autoscaler paths work on, and short enough that a re-run still reads as recovery
	// of the job the operator dispatched rather than an unexplained later one.
	defaultAbandonedRerunWaitWindow = 30 * time.Minute
	// defaultAbandonedRerunPollInterval is how often the sweeper re-asks whether
	// capacity returned. The wait is minutes-scale and the check is one cached pod
	// list per waiting owner, so a fixed short interval costs nothing and keeps the
	// re-run close to the moment the pool reopened.
	defaultAbandonedRerunPollInterval = 30 * time.Second
	// abandonedWaitExpiryGrace keeps a parked wait in the ledger past its window, so a
	// process that adopts it after a long outage still reports the expiry rather than a
	// prune on another write dropping it silently.
	abandonedWaitExpiryGrace = 24 * time.Hour
	// abandonedWaitLedgerBudget bounds one ledger write that parks or claims a wait.
	abandonedWaitLedgerBudget = 30 * time.Second
)

// Outcome label values for actions_gateway_abandoned_run_rerun_waits_total: a worker
// pod bound for the owner and the re-run was handed to the retry budget, or the wait
// window closed with the pool still unable to place one.
const (
	abandonedRerunOutcomeCapacityReturned = "capacity_returned"
	abandonedRerunOutcomeExpired          = "expired"
)

// abandonedRerunKey identifies a waiting recovery by owner and workflow run.
//
// Keyed by run rather than by job because rerun-failed-jobs is a run-level call: two
// jobs of one run abandoned together must cost one re-run and one budget slot, not two.
type abandonedRerunKey struct {
	owner client.ObjectKey
	runID string
}

// pendingAbandonedRerun is one force-cancelled abandoned run waiting for capacity.
type pendingAbandonedRerun struct {
	target      Target
	owner, repo string
	runID       string
	abandonedAt time.Time
	// tier is the acquisition tier the abandonment was detected on, carried through
	// to the recovery's log lines and its choice of budget.
	tier string
	// disruption names the abandoned worker and the attempt GAG force-cancelled to the
	// scale-set budget, so the re-run merges into one already reserved for that attempt.
	disruption rerunDisruption
	// parked reports that the wait is also held in the owner's failure ledger, which is
	// then where it is claimed: a restarted AGC or another replica may hold it too.
	parked bool
	// removalTimedOut reports that a claim of the parked wait timed out, so the ledger no
	// longer holding it does not mean another process ended it.
	removalTimedOut bool
}

// abandonedWait is a pendingAbandonedRerun as the failure ledger holds it, keyed by run ID.
type abandonedWait struct {
	ExpiresAt   time.Time `json:"expiresAt"`
	AbandonedAt time.Time `json:"abandonedAt"`
	// Repository is "owner/repo", the run's address with its key.
	Repository string `json:"repository"`
	// Disruption is the abandoned worker pod, Job its job's display name where known, and
	// FailedAttempt the attempt GAG force-cancelled, 0 where it could not be read.
	Disruption    string `json:"disruption"`
	Job           string `json:"job,omitempty"`
	FailedAttempt int    `json:"failedAttempt,omitempty"`
	// Runner is the runner registered for the worker, absent where an older AGC parked the
	// wait or the pod names none.
	Runner string `json:"runner,omitempty"`
	// Requests is the abandoned worker's placementRequests, absent where an older AGC
	// parked the wait or the worker's size is not known.
	Requests corev1.ResourceList `json:"requests,omitempty"`
	extra    map[string]json.RawMessage
}

// registerAbandonedRerun records a force-cancelled run to re-run once capacity returns.
// Called only on the cancelled force-cancel outcome: that is the state measured
// to accept rerun-failed-jobs (2026-08-05), where the false-green completejob endings
// were refused 403, and it is the only outcome in which we know the run is concluded.
//
// The re-run is deliberately not fired here. The job was abandoned because its worker
// could not be placed, so re-queueing it immediately puts it back into the pool that
// was starved, and a shortage would compound into a re-run storm.
//
// On the scale-set tier the wait is parked in the owner's failure ledger too, so an AGC
// that restarts before capacity returns adopts it (AdoptPendingReruns). A wait the ledger
// refuses is kept in this process alone.
func (p *Provisioner) registerAbandonedRerun(ctx context.Context, target Target, owner, repo, runID, tier string, d rerunDisruption, log *slog.Logger) {
	key := abandonedRerunKey{owner: target.Key(), runID: runID}
	// A parked entry may be one left behind after its re-run, which only the ledger tells.
	if cur, waiting := p.peekAbandonedRerun(key); waiting && !cur.parked {
		return
	}
	e := pendingAbandonedRerun{
		target:      target,
		owner:       owner,
		repo:        repo,
		runID:       runID,
		abandonedAt: p.nowFn(),
		tier:        tier,
		disruption:  d,
	}
	if tier == evictionTierScaleSet {
		lctx, cancel := context.WithTimeout(ctx, abandonedWaitLedgerBudget)
		held, err := p.parkAbandonedWait(lctx, target, e)
		cancel()
		if err != nil {
			log.Warn("could not park the abandoned run's re-run wait in the failure ledger; an AGC restart before capacity returns leaves the run cancelled",
				"runID", runID, "error", err)
		} else {
			p.abandonedRerunsMu.Lock()
			delete(p.abandonedReruns, key)
			p.abandonedRerunsMu.Unlock()
			e = held
		}
	}
	p.adoptAbandonedRerun(key, e)
}

// adoptAbandonedRerun adds e to this process's waiting set unless key is already there.
func (p *Provisioner) adoptAbandonedRerun(key abandonedRerunKey, e pendingAbandonedRerun) {
	p.abandonedRerunsMu.Lock()
	defer p.abandonedRerunsMu.Unlock()
	if p.abandonedReruns == nil {
		p.abandonedReruns = make(map[abandonedRerunKey]pendingAbandonedRerun)
	}
	if _, waiting := p.abandonedReruns[key]; !waiting {
		p.abandonedReruns[key] = e
	}
}

// parkAbandonedWait records e in target's ledger, returning the entry of the wait the
// ledger then holds for the run: e, or an earlier one already parked and still waiting.
func (p *Provisioner) parkAbandonedWait(ctx context.Context, target Target, e pendingAbandonedRerun) (pendingAbandonedRerun, error) {
	held := e
	held.parked = true
	err := p.updateRerunLedger(ctx, target, func(l *rerunLedger, _ time.Time) bool {
		if w := l.Abandoned[e.runID]; w != nil && !l.reservedDisruption(w.Disruption) {
			held = w.entry(target, e.runID)
			return false
		}
		l.Abandoned[e.runID] = &abandonedWait{
			ExpiresAt:     e.abandonedAt.Add(p.abandonedRerunWaitWindow() + abandonedWaitExpiryGrace),
			AbandonedAt:   e.abandonedAt,
			Repository:    e.owner + "/" + e.repo,
			Disruption:    e.disruption.key,
			Job:           e.disruption.job,
			FailedAttempt: e.disruption.failedAttempt,
			Runner:        e.disruption.workerRunner,
			Requests:      e.disruption.needs,
		}
		return true
	})
	return held, err
}

// entry returns the in-memory form of a, runID's wait in target's ledger.
func (a *abandonedWait) entry(target Target, runID string) pendingAbandonedRerun {
	owner, repo, _ := strings.Cut(a.Repository, "/")
	return pendingAbandonedRerun{
		target:      target,
		owner:       owner,
		repo:        repo,
		runID:       runID,
		abandonedAt: a.AbandonedAt,
		tier:        evictionTierScaleSet,
		disruption:  rerunDisruption{key: a.Disruption, job: a.Job, failedAttempt: a.FailedAttempt, workerRunner: a.Runner, needs: a.Requests},
		parked:      true,
	}
}

// holdsWait reports whether l's wait for e's run is e's, and not a later abandonment's.
func (l *rerunLedger) holdsWait(e pendingAbandonedRerun) bool {
	w := l.Abandoned[e.runID]
	return w != nil && w.Disruption == e.disruption.key
}

// adoptAbandonedWaits adds every wait parked in l, target's ledger, to this process's
// waiting set.
func (p *Provisioner) adoptAbandonedWaits(target Target, l *rerunLedger) {
	for runID, w := range l.Abandoned {
		p.adoptAbandonedRerun(abandonedRerunKey{owner: target.Key(), runID: runID}, w.entry(target, runID))
	}
}

// peekAbandonedRerun returns an entry without claiming it, so the sweep can decide
// against acting and leave it waiting for the next tick.
func (p *Provisioner) peekAbandonedRerun(key abandonedRerunKey) (pendingAbandonedRerun, bool) {
	p.abandonedRerunsMu.Lock()
	defer p.abandonedRerunsMu.Unlock()
	e, ok := p.abandonedReruns[key]
	return e, ok
}

// takeAbandonedRerun removes and returns an entry, reporting whether this caller claimed
// it. A parked entry is claimed by deleting it from the ledger, so of the processes
// holding it only one ends it; where that write fails the entry is put back and the error
// returned. An entry whose re-run the ledger already holds is removed and not claimed.
func (p *Provisioner) takeAbandonedRerun(ctx context.Context, key abandonedRerunKey) (pendingAbandonedRerun, bool, error) {
	p.abandonedRerunsMu.Lock()
	e, ok := p.abandonedReruns[key]
	if ok {
		delete(p.abandonedReruns, key)
	}
	p.abandonedRerunsMu.Unlock()
	if !ok || !e.parked {
		return e, ok, nil
	}
	lctx, cancel := context.WithTimeout(ctx, abandonedWaitLedgerBudget)
	defer cancel()
	held, reserved := false, false
	err := p.updateRerunLedger(lctx, e.target, func(l *rerunLedger, _ time.Time) bool {
		reserved = l.reservedDisruption(e.disruption.key)
		if held = l.holdsWait(e); !held {
			return false
		}
		delete(l.Abandoned, key.runID)
		return true
	})
	if err != nil {
		e.removalTimedOut = e.removalTimedOut || errors.Is(err, errLedgerTimedOut)
		p.adoptAbandonedRerun(key, e)
		return e, false, err
	}
	return e, (held || e.removalTimedOut) && !reserved, nil
}

// pendingAbandonedRerunKeys snapshots the waiting keys so the sweep does not hold the
// lock across a pod list, a Resolve, or a GitHub call.
func (p *Provisioner) pendingAbandonedRerunKeys() []abandonedRerunKey {
	p.abandonedRerunsMu.Lock()
	defer p.abandonedRerunsMu.Unlock()
	keys := make([]abandonedRerunKey, 0, len(p.abandonedReruns))
	for k := range p.abandonedReruns {
		keys = append(keys, k)
	}
	return keys
}

// sweepAbandonedReruns is one pass over the waiting recoveries: fire the ones whose
// owner has placed a worker pod since the abandonment, drop the ones that have waited
// out the window, and leave the rest for the next tick.
//
// It returns one done channel per recovery it armed. Each recovery's GitHub calls run
// on handleEviction's own detached, bounded context and outlive this pass, so the
// caller decides whether to wait (tests) or move on (the sweeper loop).
func (p *Provisioner) sweepAbandonedReruns(ctx context.Context) []<-chan struct{} {
	var armed []<-chan struct{}
	for _, key := range p.pendingAbandonedRerunKeys() {
		heartbeat.Stamp(ctx)
		e, ok := p.peekAbandonedRerun(key)
		if !ok {
			continue
		}
		// runID is left off the logger and named per line: handleEviction stamps its
		// own, and a logger carrying it too would emit the key twice.
		log := p.logFor().With("namespace", key.owner.Namespace, "owner", key.owner.Name)

		if p.nowFn().Sub(e.abandonedAt) >= p.abandonedRerunWaitWindow() {
			if !p.claimAbandonedRerun(ctx, key, log) {
				continue
			}
			log.Warn("capacity never returned for an abandoned run within the wait window; the run stays cancelled and needs a manual re-run",
				"runID", key.runID, "tier", e.tier, "window", p.abandonedRerunWaitWindow())
			p.countAbandonedRerunWait(e.target, abandonedRerunOutcomeExpired)
			e.target.RecordEvent(corev1.EventTypeWarning, "AbandonedRunRerunExpired", "RetryEvictedJob",
				fmt.Sprintf("run %s was force-cancelled because its worker pod was never placed, and no worker pod of this set%s was placed within %s, so it is not re-run automatically; re-run its failed jobs by hand",
					key.runID, atLeast(e.disruption.needs), p.abandonedRerunWaitWindow()))
			continue
		}

		returned, err := p.capacityReturnedSince(ctx, e.target, e.abandonedAt, e.disruption.needs)
		if err != nil {
			// Nothing was decided, so leave the entry in place and re-ask next tick
			// rather than spend its wait on an unreadable pod list.
			log.Warn("could not read the owner's worker pods; deferring the abandoned-run re-run",
				"runID", key.runID, "error", err)
			continue
		}
		if !returned {
			continue
		}

		e, held := p.holdAbandonedRerun(ctx, key, log)
		if !held {
			continue
		}
		p.countAbandonedRerunWait(e.target, abandonedRerunOutcomeCapacityReturned)
		log.Info("a worker pod was placed for this owner since the run was abandoned; re-running it",
			"runID", key.runID, "tier", e.tier)
		// The tier's per-run budget caps a run abandoned again like a repeatedly evicted
		// one. Parked like the other arms, so a job of the run that failed on its own is
		// not re-run with this one (planJobRerun).
		d := e.disruption
		d.park = true
		done := p.handleEviction(ctx, e.target, e.owner, e.repo, e.runID, log,
			p.ownerMaxEvictionRetries(ctx, e.target), 0, e.tier, recoveryCauseAbandoned, d)
		armed = append(armed, p.endAbandonedWait(ctx, key, e, done, log))
	}
	return armed
}

// holdAbandonedRerun takes key's entry from this process's waiting set to fire it, where
// the ledger still holds the wait a parked entry names; one another process has ended is
// dropped, and one the ledger cannot answer for is kept for the next pass. The wait stays
// in the ledger until the re-run has parked (endAbandonedWait), so a restart between the
// two fires it again, which resumes the reservation it already holds.
func (p *Provisioner) holdAbandonedRerun(ctx context.Context, key abandonedRerunKey, log *slog.Logger) (pendingAbandonedRerun, bool) {
	p.abandonedRerunsMu.Lock()
	e, ok := p.abandonedReruns[key]
	if ok {
		delete(p.abandonedReruns, key)
	}
	p.abandonedRerunsMu.Unlock()
	if !ok || !e.parked {
		return e, ok
	}
	lctx, cancel := context.WithTimeout(ctx, abandonedWaitLedgerBudget)
	defer cancel()
	l, _, err := p.readRerunLedger(lctx, e.target)
	if err == nil && l.MinWriterVersion > rerunLedgerVersion {
		err = errRerunLedgerReadOnly
	}
	if err != nil {
		p.adoptAbandonedRerun(key, e)
		log.Warn("could not claim the abandoned run's re-run wait in the failure ledger; retrying next pass",
			"runID", key.runID, "error", err)
		return e, false
	}
	return e, l.holdsWait(e)
}

// endAbandonedWait removes e's wait from the ledger once done, its recovery, has closed,
// and returns a channel closed after that.
func (p *Provisioner) endAbandonedWait(ctx context.Context, key abandonedRerunKey, e pendingAbandonedRerun, done <-chan struct{}, log *slog.Logger) <-chan struct{} {
	if !e.parked {
		return done
	}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		<-done
		lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abandonedWaitLedgerBudget)
		defer cancel()
		if err := p.updateRerunLedger(lctx, e.target, func(l *rerunLedger, _ time.Time) bool {
			if !l.holdsWait(e) {
				return false
			}
			delete(l.Abandoned, key.runID)
			return true
		}); err != nil {
			log.Warn("could not remove the fired abandoned run's wait from the failure ledger; an AGC restart fires it again, resuming its re-run",
				"runID", key.runID, "error", err)
		}
	}()
	return ended
}

// claimAbandonedRerun takes key's entry for this caller, logging a claim the ledger could
// not record; that entry waits for the next tick.
func (p *Provisioner) claimAbandonedRerun(ctx context.Context, key abandonedRerunKey, log *slog.Logger) bool {
	_, claimed, err := p.takeAbandonedRerun(ctx, key)
	if err != nil {
		log.Warn("could not claim the abandoned run's re-run wait in the failure ledger; retrying next pass",
			"runID", key.runID, "error", err)
	}
	return claimed
}

// ownerMaxEvictionRetries reads the owner's retry budget from its live spec, for a
// recovery released after the reconcile that detected it, falling back to the
// provisioner-level default when the owner cannot be read. A budget we cannot read
// must not become an unbounded one.
func (p *Provisioner) ownerMaxEvictionRetries(ctx context.Context, target Target) int {
	if retries, _, ok := target.EvictionRetries(ctx); ok {
		return retries
	}
	return p.MaxEvictionRetries
}

// capacityReturnedSince reports whether any of the owner's worker pods requesting at
// least needs bound to a node after t; with needs nil, any pod. Binding is the
// evidence-of-capacity test: the scheduler placing a pod of this owner's shape is what
// proves the pool can hold another one, and the pod's phase is irrelevant (one still
// pulling images proves as much as one running). A smaller pod proves nothing for a
// larger one.
func (p *Provisioner) capacityReturnedSince(ctx context.Context, target Target, t time.Time, needs corev1.ResourceList) (bool, error) {
	var pods corev1.PodList
	if err := p.Client.List(ctx, &pods,
		client.InNamespace(target.Key().Namespace),
		client.MatchingLabels(target.PodOwnerLabels()),
	); err != nil {
		return false, err
	}
	for i := range pods.Items {
		if at, ok := PodScheduledAt(&pods.Items[i]); ok && at.After(t) && covers(placementRequests(&pods.Items[i].Spec), needs) {
			return true, nil
		}
	}
	return false, nil
}

// placementRequests is the CPU and memory the scheduler must find on a node for spec:
// its effective requests, or its pod-level ones where those are larger.
func placementRequests(spec *corev1.PodSpec) corev1.ResourceList {
	eff := podEffectiveRequests(spec)
	out := corev1.ResourceList{}
	for _, name := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		q := eff[name]
		if spec.Resources != nil {
			if pod, ok := spec.Resources.Requests[name]; ok && pod.Cmp(q) > 0 {
				q = pod
			}
		}
		if !q.IsZero() {
			out[name] = q
		}
	}
	return out
}

// covers reports whether have holds at least needs of every resource needs names.
func covers(have, needs corev1.ResourceList) bool {
	for name, q := range needs {
		if h := have[name]; h.Cmp(q) < 0 {
			return false
		}
	}
	return true
}

// atLeast phrases needs for an Event, "" where it names nothing.
func atLeast(needs corev1.ResourceList) string {
	if len(needs) == 0 {
		return ""
	}
	var parts []string
	for _, name := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		if q, ok := needs[name]; ok {
			parts = append(parts, string(name)+" "+q.String())
		}
	}
	return " requesting at least as much as the abandoned one (" + strings.Join(parts, ", ") + ")"
}

// countAbandonedRerunWait records how a wait ended.
func (p *Provisioner) countAbandonedRerunWait(target Target, outcome string) {
	if p.Metrics == nil || p.Metrics.AbandonedRunRerunWaits == nil {
		return
	}
	key := target.Key()
	p.Metrics.AbandonedRunRerunWaits.WithLabelValues(key.Namespace, key.Name, outcome).Inc()
}

// abandonedRerunWaitWindow returns how long a recovery waits for capacity, honouring
// the AbandonedRerunWaitWindow override (zero means the default).
func (p *Provisioner) abandonedRerunWaitWindow() time.Duration {
	if p.AbandonedRerunWaitWindow > 0 {
		return p.AbandonedRerunWaitWindow
	}
	return defaultAbandonedRerunWaitWindow
}

// PodScheduledAt returns when the scheduler bound the pod — the PodScheduled=True
// condition's transition time — and whether it has been bound at all. Binding is what
// makes a pod evidence of placeable capacity, so this deliberately ignores the pod's
// phase: a bound pod still pulling images proves as much as a running one.
//
// Exported because both readers of that evidence need the same answer: the capacity
// gate's latch and the abandoned-run re-run trigger.
func PodScheduledAt(pod *corev1.Pod) (time.Time, bool) {
	for i := range pod.Status.Conditions {
		c := &pod.Status.Conditions[i]
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionTrue {
			return c.LastTransitionTime.Time, true
		}
	}
	return time.Time{}, false
}

// AbandonedRerunSweeper drives the capacity-returned trigger for force-cancelled
// abandoned runs. It implements sigs.k8s.io/controller-runtime/pkg/
// manager.Runnable; wire it with mgr.Add. It runs on every replica (NeedLeaderElection
// is false): each sweeps the waits it registered or adopted.
type AbandonedRerunSweeper struct {
	// Liveness tracks the sweep loop. Nil disables it.
	Liveness *heartbeat.Monitor

	p        *Provisioner
	interval time.Duration
}

// NewAbandonedRerunSweeper returns an AbandonedRerunSweeper for p ticking every
// p.AbandonedRerunSweepInterval.
func NewAbandonedRerunSweeper(p *Provisioner) *AbandonedRerunSweeper {
	return &AbandonedRerunSweeper{p: p, interval: cmp.Or(p.AbandonedRerunSweepInterval, defaultAbandonedRerunPollInterval)}
}

// Start runs the poll loop until ctx is cancelled. It satisfies
// sigs.k8s.io/controller-runtime/pkg/manager.Runnable.
func (s *AbandonedRerunSweeper) Start(ctx context.Context) error {
	t := time.NewTicker(s.interval)
	defer t.Stop()
	log := s.p.logFor()
	log.Info("abandoned-run re-run sweeper started",
		"interval", s.interval, "waitWindow", s.p.abandonedRerunWaitWindow())
	beat := s.Liveness.Register("abandoned-run re-run sweeper", heartbeat.DefaultBound)
	defer beat.Stop()
	ctx = heartbeat.WithBeat(ctx, beat)
	for {
		beat.Expect(s.interval)
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			// The recoveries are deliberately not waited on: each outlives this tick
			// on handleEviction's own bounded context, and blocking here would stall
			// every other waiting run behind one slow GitHub call.
			if n := len(s.p.sweepAbandonedReruns(ctx)); n > 0 {
				log.Info("re-ran abandoned runs whose capacity returned", "count", n)
			}
			// The same tick re-checks stranded-job walks that declined, so the
			// re-check does not depend on a reconcile following the start's stamp.
			if n := len(s.p.sweepStrandedRechecks(ctx)); n > 0 {
				log.Info("force-cancelled jobs left without a runner, found on re-check", "count", n)
			}
			// And finishes recoveries another process claimed and did not, ahead of the
			// parked re-runs they become.
			if n := len(s.p.sweepInterruptedRecoveries(ctx)); n > 0 {
				log.Info("resumed recoveries another process left unfinished", "count", n)
			}
			// And releases parked retry-class re-runs whose run has concluded;
			// its 30-second cadence is the fastest those are polled at.
			if n := len(s.p.sweepPendingReruns(ctx)); n > 0 {
				log.Info("released parked re-runs whose run concluded", "count", n)
			}
			// And ends a retry class's pause on time, so its paused gauge drops when the
			// cooldown passes rather than at the class's next fire.
			s.p.closeExpiredBreakers(s.p.nowFn())
		}
	}
}

// NeedLeaderElection reports that the sweeper runs on every replica, not only the
// leader: each AGC instance sweeps the recoveries it holds.
func (s *AbandonedRerunSweeper) NeedLeaderElection() bool { return false }
