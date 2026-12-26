package provisioner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Eviction recovery on the scale-set tier. ProvisionScaleSetWorker is fire-and-forget,
// so no goroutine waits on the worker pod or holds its run identity. The identity is
// stamped on the pod instead (AnnotationRunID / AnnotationRepository), and
// MarkScaleSetJobStarted replaces it with the started job's run, since the run a worker
// serves need not be the one its pod was created for. Detection is the owning
// reconciler's, in two paths that share one judge and one claim:
// RecoverDisruptedScaleSetWorker on each worker-pod watch event, and
// RecoverEvictedScaleSetWorkers listing every reconcile for what no event reached.
// handleEviction and its re-run loop are reused; the budget is the owner's failure
// ledger (rerun_ledger.go). Design: docs/design/04-operational-flows.md, "Worker Pod
// Eviction and Auto-Retry", "On the scale-set tier".

// Eviction-recovery tiers, which select the budget and name a recovery in its log line.
const (
	evictionTierClassic  = "classic"
	evictionTierScaleSet = "scaleset"
)

// RecoverEvictedScaleSetWorkers finds this owner's scale-set worker pods that lost their
// job to a disruption — the kubelet's node-pressure eviction, kube-scheduler preemption,
// or an external graceful deletion such as a drain — claims each one, and
// triggers the same automatic re-run the classic tier performs. A worker deleted before
// any container ran takes the same claim but has its run force-cancelled first
// (abandoned_scaleset.go). It returns a done channel that closes once every recovery it
// started has finished, to block on (tests) or ignore (the reconciler, which must not
// stall on GitHub).
//
// It is safe and cheap to call every reconcile: the List is served from the shared
// informer cache, and a pod is acted on at most once ever. It is a no-op for the classic
// tier, whose pods carry no LabelAcquisitionProtocol. RecoverDisruptedScaleSetWorker acts
// on the watch event; this scan covers what no event reaches, and the claim arbitrates.
//
// Call it BEFORE the reaper, which deletes terminal pods once spec.completedPodTTL
// elapses and would drop the evidence. A returned error means the scan itself failed: a
// pod that cannot be claimed or has no run identity is logged, counted, and skipped.
func (p *Provisioner) RecoverEvictedScaleSetWorkers(ctx context.Context, target Target) (<-chan struct{}, error) {
	key := target.Key()
	log := p.logForKey(key)
	p.startWaits.scanned(key.String(), p.nowFn())

	selector := map[string]string{LabelAcquisitionProtocol: AcquisitionProtocolScaleSet}
	for k, v := range target.PodOwnerLabels() {
		selector[k] = v
	}
	var pods corev1.PodList
	if err := p.Client.List(ctx, &pods,
		client.InNamespace(key.Namespace),
		client.MatchingLabels(selector),
	); err != nil {
		return closedChan(), fmt.Errorf("provisioner: list scale-set worker pods: %w", err)
	}

	var recoverable []disruptedScaleSetWorker
	for i := range pods.Items {
		if d, ok := judgeScaleSetDisruption(log, &pods.Items[i]); ok {
			recoverable = append(recoverable, d)
		}
	}
	if len(recoverable) == 0 {
		return closedChan(), nil
	}

	// Resolve only once there is something to recover, so the common path costs one
	// cached List and nothing else. maxEvictionRetries/evictionRetryDelay come from the
	// same resolved spec the classic path passes to handleEviction, so a per-owner
	// override applies identically on both tiers.
	spec, err := target.Resolve(ctx)
	if err != nil {
		return closedChan(), fmt.Errorf("provisioner: resolve provisioning spec for eviction recovery: %w", err)
	}

	var recoveries []<-chan struct{}
	for _, d := range recoverable {
		recoveries = append(recoveries, p.recoverDisruptedScaleSetWorker(ctx, target, spec, log, d))
	}

	done := make(chan struct{})
	go func() {
		for _, r := range recoveries {
			<-r
		}
		close(done)
	}()
	return done, nil
}

// RecoverDisruptedScaleSetWorker is RecoverEvictedScaleSetWorkers for one pod, handed
// straight from the owning reconciler's worker-pod watch with the event's own object. A
// drained worker is readable only for the seconds between the kubelet publishing its
// terminal phase and removing the object, which the scan can miss while a reconcile is
// in flight, so this path claims the pod without waiting for the queue.
//
// pod is judged as delivered and mutated by the claim, so pass the event's object —
// never a re-read, which can already be NotFound — as a copy the cache does not own. A
// pod that is not a scale-set worker, or not a recoverable disruption, is a no-op. The
// claim arbitrates against the scan and against other replicas exactly as it does for
// the scan, so a pod both paths see is recovered once.
func (p *Provisioner) RecoverDisruptedScaleSetWorker(ctx context.Context, target Target, pod *corev1.Pod) (<-chan struct{}, error) {
	return p.recoverScaleSetWorker(ctx, target, pod, false)
}

// recoverScaleSetWorker is RecoverDisruptedScaleSetWorker for a pod that is gone or not.
// A gone pod's kill waits for no reason, since none can be written on it now.
func (p *Provisioner) recoverScaleSetWorker(ctx context.Context, target Target, pod *corev1.Pod, gone bool) (<-chan struct{}, error) {
	if pod.Labels[LabelAcquisitionProtocol] != AcquisitionProtocolScaleSet {
		return closedChan(), nil
	}
	log := p.logForKey(target.Key())
	d, ok := judgeScaleSetDisruption(log, pod)
	if !ok {
		return closedChan(), nil
	}
	d.gone = gone
	spec, err := target.Resolve(ctx)
	if err != nil {
		return closedChan(), fmt.Errorf("provisioner: resolve provisioning spec for eviction recovery: %w", err)
	}
	return p.recoverDisruptedScaleSetWorker(ctx, target, spec, log, d), nil
}

// disruptedScaleSetWorker pairs a recoverable pod with the cause that made it
// recoverable, so the metrics and the operator-facing wording downstream say which
// disruption actually happened.
type disruptedScaleSetWorker struct {
	pod   *corev1.Pod
	cause string
	// abandoned routes the pod to the force-cancel path instead of the parked re-run the
	// other arms take: it never ran its job, so the run has to be concluded before
	// a re-run is legal (abandoned_scaleset.go).
	abandoned bool
	// gone is a pod the API no longer has.
	gone bool
}

// judgeScaleSetDisruption classifies one unclaimed scale-set worker pod against the
// recovery arms, then the retry classes (oom_class.go), which only a pod no
// disruption took can reach. A terminating worker neither arm accepted is logged, and saying so is
// the point: an unrecovered pod looks the same whether it was judged or never seen.
// Debug because declining is usually right — a cleanup delete of an
// already-failed pod is exactly what the ordering check exists to reject.
func judgeScaleSetDisruption(log *slog.Logger, pod *corev1.Pod) (disruptedScaleSetWorker, bool) {
	switch cause, ok := disruptionAwaitingRecovery(pod); {
	case ok:
		return disruptedScaleSetWorker{pod: pod, cause: cause}, true
	case oomKilledAwaitingRecovery(pod):
		return disruptedScaleSetWorker{pod: pod, cause: recoveryCauseOOM}, true
	case abandonedAwaitingRecovery(pod):
		return disruptedScaleSetWorker{pod: pod, cause: recoveryCauseAbandoned, abandoned: true}, true
	case externallyDeletedTerminalWorker(pod):
		log.Debug("externally deleted scale-set worker did not qualify as a recoverable disruption; no automatic re-run",
			"podName", pod.Name,
			"deletionRequestedAt", deletionRequestedAt(pod).UTC().Format(time.RFC3339),
			"terminatedAt", podTerminationRecordTime(pod).UTC().Format(time.RFC3339))
	}
	return disruptedScaleSetWorker{}, false
}

// recoverDisruptedScaleSetWorker claims d's pod and starts its recovery — the per-pod
// step both detection paths share. The returned done channel closes when the recovery
// finishes, at once where the claim was lost or the pod carries nothing to re-run.
func (p *Provisioner) recoverDisruptedScaleSetWorker(ctx context.Context, target Target, spec *ResolvedSpec, log *slog.Logger, d disruptedScaleSetWorker) <-chan struct{} {
	key := target.Key()
	// cause is deliberately NOT on podLog: handleEviction puts it on every line it
	// emits, and a logger-level attribute would duplicate the key on those.
	pod, cause := d.pod, d.cause
	podLog := log.With("podName", pod.Name)

	// Ahead of the claim and of every read of the pod's identity, which names the job the
	// worker was created for until its start is recorded.
	if cause == recoveryCauseOOM && oomAwaitingStart(pod) {
		if pod = p.awaitStart(ctx, target, pod, podLog); pod == nil {
			return closedChan()
		}
	}
	if _, waiting := p.awaitingOOMReason(pod, p.nowFn()); cause == recoveryCauseOOM && waiting && !d.gone {
		podLog.Debug("runner was killed for memory and no reporter's reason for it has come yet; waiting for one")
		return closedChan()
	}
	// The stamp's patch overwrites what it is given with the server's copy.
	stamped := pod
	waits := false
	if cause != recoveryCauseOOM && !d.abandoned {
		pod, waits = p.resolveStart(key, pod)
	}

	// Claim before calling GitHub, and off the pod: the claim outlives the pod the
	// evidence was read from, so a drain that removes the object seconds after the
	// container exits no longer costs the run its recovery.
	if err := p.claimDisruptionRecovery(ctx, target, pod.Name, pod.Annotations[AnnotationStartedJobID], cause, claimedWorkerOf(pod)); err != nil {
		switch {
		case errors.Is(err, errRecoveryClaimHeld):
			// The other detection path, another reconcile, or another replica owns this
			// recovery. The mechanism working, not an error.
			podLog.Debug("scale-set worker disruption already claimed elsewhere; skipping", "cause", cause)
		case errors.Is(err, errLedgerTimedOut):
			// A claim that was recorded turns every later scan away, so the sweeper has to
			// look for it; one that was not leaves the pod to the next scan.
			p.watchInterrupted(target)
			podLog.Warn("claiming a scale-set worker disruption timed out; it is recovered if the claim was recorded, or if a later scan still finds the pod",
				"cause", cause, "error", err)
			p.recordEvidenceLost(target, cause, fmt.Sprintf("worker pod %s was lost to %s, and recording its recovery timed out. Its job is still re-run automatically if the record was written, or if the pod is still there at the next reconcile. If the run concludes and is not re-run within a few minutes, re-run it by hand", pod.Name, cause))
		default:
			// No durable claim could be recorded, so re-running would risk a second
			// claimant spending another slot of the run's budget for one disruption.
			// An operator has to re-run the job by hand.
			podLog.Warn("scale-set worker disruption could not be claimed durably; its run will not be re-run automatically",
				"cause", cause, "error", err)
			p.recordEvidenceLost(target, cause, fmt.Sprintf("worker pod %s was lost to %s, but its recovery could not be recorded durably, so its job cannot be re-run automatically; a manual re-run is required", pod.Name, cause))
		}
		return closedChan()
	}

	// Stamp the pod so the scan's cache-level filter skips it next reconcile. It is no
	// longer the lock, so failing here costs nothing: a pod already gone has no later
	// pass to filter, and one still there costs a redundant ledger read on the next.
	if err := p.stampEvictionHandled(ctx, stamped); err != nil {
		podLog.Debug("could not stamp the eviction-handled marker on a claimed scale-set worker",
			"cause", cause, "error", err)
	}

	d.pod = pod
	return p.recoverHeld(ctx, target, spec, podLog, d, waits, ownLimitEviction(pod))
}

// recordEvidenceLost counts and reports a disruption whose claim was not seen to be recorded.
func (p *Provisioner) recordEvidenceLost(target Target, cause, message string) {
	key := target.Key()
	if p.Metrics != nil {
		p.Metrics.EvictionRecoveryEvidenceLost.WithLabelValues(key.Namespace, key.Name, cause).Inc()
	}
	target.RecordEvent(corev1.EventTypeWarning, "EvictionRecoveryEvidenceLost", "RecoverEvictedWorker", message)
}

// resolveStart returns pod carrying its runner's job start where this process has handled
// one, and reports whether its disruption has to wait for one (unstarted_worker.go).
func (p *Provisioner) resolveStart(set types.NamespacedName, pod *corev1.Pod) (_ *corev1.Pod, waits bool) {
	runner := pod.Annotations[AnnotationRunnerName]
	if pod.Annotations[AnnotationStartedJobID] != "" || runner == "" {
		return pod, false
	}
	if job, ok := p.recentStarts.lookup(set, runner); ok {
		return withStart(set.Name, pod, job), false
	}
	return pod, true
}

// recoverHeld recovers d, whose claim is held, and ends the claim with the recovery. One
// that waits for its runner's start keeps the claim open until the wait's own recovery ends.
func (p *Provisioner) recoverHeld(ctx context.Context, target Target, spec *ResolvedSpec, podLog *slog.Logger, d disruptedScaleSetWorker, waits bool, ownLimit string) <-chan struct{} {
	if waits {
		return p.awaitUnstarted(ctx, target, spec, podLog, d.pod, d.cause, ownLimit)
	}
	return p.endingClaim(ctx, target, d.pod.Name, podLog, func(ctx context.Context) <-chan struct{} {
		// A never-started worker has no failed job for rerun-failed-jobs to act on, so it
		// takes the force-cancel-then-defer path, which reads its own identity.
		if d.abandoned {
			return p.recoverAbandoned(ctx, target, d.pod, abandonedDetectionOf(d.pod))
		}
		return p.recoverAsCreated(ctx, target, spec, podLog, d.pod, d.cause, ownLimit)
	})
}

// recoverAsCreated is recoverClaimed for a worker that may have no start recorded, which
// names the job it was created for: its run is spared where another worker started that
// job, and a failed List recovers it.
func (p *Provisioner) recoverAsCreated(ctx context.Context, target Target, spec *ResolvedSpec, podLog *slog.Logger, pod *corev1.Pod, cause, ownLimit string) <-chan struct{} {
	if pod.Annotations[AnnotationStartedJobID] == "" {
		workers, err := p.liveScaleSetWorkers(ctx, target)
		switch {
		case err != nil:
			podLog.Warn("could not list the set's workers to check whether another one holds this worker's job; recovering it by its own run identity",
				"error", err)
		case workers.startedElsewhere(target.Key().Name, pod.Name):
			podLog.Info("scale-set worker was disrupted before its runner started a job, and the job it was created for is running on another worker; not re-running that job's run",
				"cause", cause, "runID", pod.Annotations[AnnotationRunID])
			return closedChan()
		}
	}
	return p.recoverClaimed(ctx, target, spec, podLog, pod, cause, ownLimit)
}

// recoverClaimed re-runs the job pod names, its disruption claimed. ownLimit is the
// kubelet's message where the worker was evicted for its own limit, which withholds it.
func (p *Provisioner) recoverClaimed(ctx context.Context, target Target, spec *ResolvedSpec, podLog *slog.Logger, pod *corev1.Pod, cause, ownLimit string) <-chan struct{} {
	key := target.Key()
	owner, repo, runID, ok := runIdentityFromPod(pod)
	if !ok {
		// Neither the assignment nor the start of the job the worker was serving carried
		// a complete run identity, so there is nothing to re-run. Surface it: this is the one failure mode that makes the
		// whole mechanism silently inert, and an operator seeing disrupted jobs stay
		// failed needs to be told why rather than left to infer it.
		podLog.Warn("scale-set worker was disrupted but its run identity is unknown; automatic re-run skipped", "cause", cause)
		if p.Metrics != nil {
			p.Metrics.EvictionRecoveryIdentityUnknown.WithLabelValues(key.Namespace, key.Name, cause).Inc()
		}
		target.RecordEvent(corev1.EventTypeWarning, "EvictionRecoveryIdentityUnknown", "RecoverEvictedWorker",
			fmt.Sprintf("worker pod %s was lost to %s but carries no workflow-run identity, so its job cannot be re-run automatically; a manual re-run is required", pod.Name, cause))
		return closedChan()
	}

	if cause == recoveryCauseEviction && ownLimit != "" {
		p.withholdOwnLimitRerun(target, runID, evictionTierScaleSet, podLog, ownLimit)
		return closedChan()
	}
	if cause == recoveryCauseOOM {
		return p.recoverOOMKilled(ctx, target, spec, pod, owner, repo, runID, podLog)
	}
	// Parked like a class re-run, so the release can re-run this job alone where another
	// job of the run failed on its own (planJobRerun), which needs the run concluded.
	disruption := disruptionOf(pod)
	disruption.park = true
	return p.handleEviction(ctx, target, owner, repo, runID, podLog, spec.MaxEvictionRetries, spec.EvictionRetryDelay, evictionTierScaleSet, cause,
		disruption)
}

// disruptionOf names one disrupted worker's job to the re-run path.
func disruptionOf(pod *corev1.Pod) rerunDisruption {
	d := rerunDisruption{key: pod.Name, job: pod.Annotations[annotationJobName], assignedAt: pod.CreationTimestamp.Time,
		workerRunner: pod.Annotations[AnnotationRunnerName]}
	if pod.Annotations[AnnotationStartedJobID] != "" {
		d.runner = pod.Annotations[AnnotationRunnerName]
	}
	return d
}

// disruptionAwaitingRecovery reports whether pod is a scale-set worker that lost its job
// to a disruption the gateway recovers from, and whose disruption has not been
// adjudicated yet. The returned cause labels which one, for the metrics and the
// operator-facing wording.
//
// Four causes qualify: the kubelet's node-pressure eviction (one evicted for its own
// limit is still claimed here, then withheld by withholdOwnLimitRerun), kube-scheduler
// preemption, a node shutdown, and an external graceful deletion whose victim reached
// PodFailed before the object went away (deletion.go). A worker none of whose containers
// started is NOT recovered here, nor is a pod deleted without ever publishing a terminal
// phase; abandonedAwaitingRecovery takes both shapes. The boundary, row by row: docs/design/04-operational-flows.md, "Which
// disruptions are recovered".
//
// Three invariants a change here must keep:
//
//   - A pod already carrying AnnotationEvictionHandledAt is skipped. That keeps the scan
//     off a pod it has already adjudicated; what makes recovery at-most-once is the
//     recovery-claim ledger.
//   - A preempted or drained pod is readable only until the kubelet finishes tearing it
//     down. What keeps that window reachable is the worker-pod watch predicate admitting
//     the update where a pod newly becomes a preemption victim, and the phase-change
//     edge for the drain shape. Do not narrow that predicate.
//   - The deletion arm shares the classic waiter's predicate
//     (externallyDeletedBeforeTerminal), which orders the mark against the pod's
//     terminal time, so a cleanup delete of an already-failed pod and a deleted worker
//     whose container never started are not re-run on THIS path.
func disruptionAwaitingRecovery(pod *corev1.Pod) (cause string, ok bool) {
	if _, handled := pod.Annotations[AnnotationEvictionHandledAt]; handled {
		return "", false
	}
	switch {
	case pod.Status.Phase == corev1.PodFailed && pod.Status.Reason == podReasonEvicted && podEverStarted(pod):
		return recoveryCauseEviction, true
	case PreemptedByScheduler(pod) && podEverStarted(pod):
		return recoveryCausePreemption, true
	case LostToNodeShutdown(pod):
		return recoveryCauseNodeShutdown, true
	case pod.Status.Phase == corev1.PodFailed && externallyDeletedBeforeTerminal(pod):
		return recoveryCauseDeletion, true
	default:
		return "", false
	}
}

// externallyDeletedTerminalWorker reports whether pod is an unclaimed scale-set worker
// that something other than the AGC deleted and that reached PodFailed — the
// preconditions the two deletion-driven arms share (disruptionAwaitingRecovery's
// deletion case, and abandonedAwaitingRecovery). A pod matching it that neither arm
// accepted has been judged and declined, and the scan logs it, so a declined drain is
// separable from one no judge ever got a look at.
func externallyDeletedTerminalWorker(pod *corev1.Pod) bool {
	if _, claimed := pod.Annotations[AnnotationEvictionHandledAt]; claimed {
		return false
	}
	if pod.DeletionTimestamp.IsZero() || deletedByAGC(pod) {
		return false
	}
	return pod.Status.Phase == corev1.PodFailed
}

// podReasonEvicted is the Pod.Status.Reason the kubelet sets when it evicts a pod,
// under node pressure or for exceeding the pod's own limit — the signal both tiers
// branch on, with ownLimitEviction withholding the re-run for the second.
const podReasonEvicted = "Evicted"

// stampEvictionHandled marks pod as adjudicated, so the recovery scan's cache-level
// filter skips it on every later reconcile until the reaper takes it. It is what an
// operator reads to see that a disruption was acted on, and it is what the e2e samples.
//
// It is not the lock: that is the recovery-claim ledger, taken before this is written,
// so this is a plain merge patch. The returned error is advisory: every caller logs it
// and proceeds.
func (p *Provisioner) stampEvictionHandled(ctx context.Context, pod *corev1.Pod) error {
	patch := client.MergeFrom(pod.DeepCopy())
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations[AnnotationEvictionHandledAt] = p.nowFn().UTC().Format(time.RFC3339)
	return p.Client.Patch(ctx, pod, patch)
}

// runIdentityFromPod reads back the workflow-run identity stamped on a scale-set worker
// pod — the started job's once its runner starts one, the assigned job's before that —
// as the (owner, repo, run_id) triple rerun-failed-jobs addresses a run by. ok is false unless all three are present and
// the repository annotation is a well-formed "owner/repo" — a partial identity cannot
// name a run, and guessing at one would re-run the wrong thing.
func runIdentityFromPod(pod *corev1.Pod) (owner, repo, runID string, ok bool) {
	runID = pod.Annotations[AnnotationRunID]
	if runID == "" || runID == "0" {
		return "", "", "", false
	}
	o, r, found := strings.Cut(pod.Annotations[AnnotationRepository], "/")
	if !found || o == "" || r == "" {
		return "", "", "", false
	}
	return o, r, runID, true
}

// closedChan returns an already-closed done channel, for the paths that start no
// recovery at all. Returning a closed channel rather than nil means a caller can
// always receive from the result without a nil check.
func closedChan() <-chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}
