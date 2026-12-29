package provisioner

import (
	"context"
	"fmt"
	"log/slog"

	corev1 "k8s.io/api/core/v1"
)

// Abandoned-run recovery on the scale-set tier: a worker removed before any container
// ran has its run force-cancelled first, then registered for the capacity-gated re-run.
// It is not an arm of disruptionAwaitingRecovery, whose arms feed rerun-failed-jobs: a
// job that never ran produced no failed job for that call to act on.
//
// Two seams detect it, disjoint because the reaper stamps AnnotationDeletionReason
// before it deletes and the scan arm requires the absence of that stamp: the reaper's
// own pending_deadline delete (reapHooks.recoverAbandoned), and abandonedAwaitingRecovery
// in the RecoverEvictedScaleSetWorkers scan. A completed_pending reap and a gateway
// teardown reap are not recovered.
//
// Design: docs/design/04-operational-flows.md, "Stuck-Pending Worker Pod", "On the
// scale-set tier".

// Detection labels for the recovery's log line: which of the two seams observed the
// abandonment.
const (
	// abandonedDetectionReaped is the reaper deleting a worker that never left Pending.
	abandonedDetectionReaped = "pending_deadline_reap"
	// abandonedDetectionDeleted is an external delete of a still-Pending worker, caught
	// in the scan by the transient Failed-with-mark it publishes.
	abandonedDetectionDeleted = "external_deletion"
	// abandonedDetectionNodeLost is a still-Pending worker failed by its node going away,
	// caught in the scan by the node-loss DisruptionTarget it carries.
	abandonedDetectionNodeLost = "node_lost"
	// abandonedDetectionPreempted and abandonedDetectionEvicted are a worker kube-scheduler
	// preempted, or the kubelet evicted, before any of its containers started.
	abandonedDetectionPreempted = "preempted"
	abandonedDetectionEvicted   = "evicted"
)

// RecoverAbandonedScaleSetWorker is the reaper's entry point: call it after deleting a
// worker pod that never left Pending past its pendingPodDeadline, with the pod object
// the reaper still holds.
func (p *Provisioner) RecoverAbandonedScaleSetWorker(ctx context.Context, target Target, pod *corev1.Pod) <-chan struct{} {
	return p.recoverAbandoned(ctx, target, pod, abandonedDetectionReaped)
}

// recoverAbandoned force-cancels the workflow run behind a scale-set worker pod that
// was removed before any of its containers ran, and registers the run for automatic
// re-run once the owner places a worker pod again. detection names which seam
// observed it, for the log line only.
//
// It returns a done channel that closes once the force-cancel has finished, so a caller
// may block on it (tests) or ignore it (the reconciler and the reaper, neither of which
// may stall on GitHub). The call runs on a context detached from ctx — a reconcile's
// context is cancelled the moment Reconcile returns, and the POST must outlive it —
// bounded by forceCancelAbandonedRun's own timeouts and re-reads.
//
// A no-op for a pod that is not a scale-set worker: the classic tier recovers the same
// shape from the goroutine that owns the pod, and recovering it twice would spend a
// second slot of the run's shared retry budget.
func (p *Provisioner) recoverAbandoned(ctx context.Context, target Target, pod *corev1.Pod, detection string) <-chan struct{} {
	if pod.Labels[LabelAcquisitionProtocol] != AcquisitionProtocolScaleSet {
		return closedChan()
	}
	key := target.Key()
	log := p.logForKey(key).With("podName", pod.Name)

	// The pod names the job it was created for, which another runner may hold; then the job
	// left without one is recovered instead. A placed worker's idle neighbours can take its
	// job. Why: docs/design/04-operational-flows.md, "Orphaned Running Worker Pod".
	owner, repo, runID, ok := runIdentityFromPod(pod)
	job := pod.Annotations[annotationJobName]
	needs := placementRequests(&pod.Spec)
	if workers, err := p.liveScaleSetWorkers(ctx, target); err != nil {
		log.Warn("could not list the set's workers to check whether another one holds this worker's job; recovering it by its own run identity",
			"error", err)
	} else if placedBeforeLoss(detection) && workers.idleBesides(pod.Name) {
		log.Info("scale-set worker was removed before it ran, but an idle worker of its set can still take a job; not force-cancelling",
			"detection", detection, "runID", pod.Annotations[AnnotationRunID])
		return closedChan()
	} else if workers.startedElsewhere(key.Name, pod.Name) {
		stranded, found := p.strandedJobFor(ctx, target, workers, pod.Name, log)
		if !found {
			log.Info("scale-set worker was removed before it ran, but another worker's runner started the job it was created for, and the job left without a runner could not be named; not force-cancelling",
				"detection", detection, "runID", pod.Annotations[AnnotationRunID])
			return closedChan()
		}
		log.Info("scale-set worker was removed before it ran, and another worker's runner started the job it was created for; recovering the job left without a runner instead",
			"detection", detection, "jobID", stranded.JobID, "runID", stranded.RunID)
		owner, repo, runID = stranded.Owner, stranded.Repository, stranded.RunID
		ok = owner != "" && repo != "" && runID != "" && runID != "0"
		job, needs = "", nil
	} else if ok && p.runStartedOnSet(ctx, target, workers, runID, log) {
		p.withholdForRunningJob(target, runID, "", log)
		return closedChan()
	}

	if !ok {
		// Counted as the tier's identity-unknown failure rather than as a force-cancel
		// outcome, so the two counters stay disjoint: on this tier
		// abandoned_run_force_cancels_total{outcome="identity_unknown"} is unreachable
		// by construction, and this is the series that says the assignment message
		// carried no run identity.
		log.Warn("scale-set worker was removed before it ran but its run identity is unknown; force-cancel and automatic re-run skipped",
			"detection", detection)
		if p.Metrics != nil {
			p.Metrics.EvictionRecoveryIdentityUnknown.WithLabelValues(key.Namespace, key.Name, recoveryCauseAbandoned).Inc()
		}
		target.RecordEvent(corev1.EventTypeWarning, "EvictionRecoveryIdentityUnknown", "RecoverAbandonedWorker",
			fmt.Sprintf("worker pod %s was removed before it ran but carries no workflow-run identity, so its run cannot be force-cancelled or re-run automatically; GitHub cancels it at its ~15-minute unstarted-job timeout and a manual re-run is required", pod.Name))
		return closedChan()
	}

	log.Warn("scale-set worker pod was removed before it ran; force-cancelling its run",
		"detection", detection, "runID", runID)
	if job != "" {
		p.reportUnplacedRaise(ctx, target, pod, runID, job, log)
	}
	return p.forceCancelInBackground(ctx, target, owner, repo, runID, log, rerunDisruption{key: pod.Name, job: job, needs: needs,
		assignedAt: pod.CreationTimestamp.Time, placed: placedBeforeLoss(detection), workerRunner: pod.Annotations[AnnotationRunnerName]})
}

// reportUnplacedRaise events a worker removed unschedulable while it requested the
// memory an out-of-memory retry raised for job: no node may hold the raise, which
// nothing here can see, since the AGC reads no nodes and a full cluster reads the same.
func (p *Provisioner) reportUnplacedRaise(ctx context.Context, target Target, pod *corev1.Pod, runID, job string, log *slog.Logger) {
	why, unschedulable := unschedulableMessage(pod)
	if !unschedulable {
		return
	}
	key, fkey := target.Key(), failureKey(runID, job)
	f, loaded := p.failureIndex.floor(key, fkey)
	if !loaded {
		if _, _, err := p.readRerunLedger(ctx, target); err != nil {
			log.Warn("could not read the failure ledger to check the unplaced worker for a raised memory limit", "error", err)
			return
		}
		f, _ = p.failureIndex.floor(key, fkey)
	}
	if f == nil || !f.RequestsFollow {
		return
	}
	request, _ := containerMemory(pod, f.Container)
	if request.Cmp(f.KilledLimit) <= 0 {
		return
	}
	target.RecordEvent(corev1.EventTypeWarning, "RaisedMemoryUnplaced", "RecoverAbandonedWorker",
		fmt.Sprintf("worker pod %s for run %s requested the memory an out-of-memory retry raised job %q to, %s from %s, and was never placed: %s. If no node of the set holds that beside the pod's other containers, set spec.sizing.maxRequests.memory to what one does, which caps later raises",
			pod.Name, runID, job, request.String(), f.KilledLimit.String(), why))
}

// unschedulableMessage returns the scheduler's message on pod's PodScheduled=False
// condition, and whether the reason is Unschedulable.
func unschedulableMessage(pod *corev1.Pod) (string, bool) {
	for i := range pod.Status.Conditions {
		c := &pod.Status.Conditions[i]
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse && c.Reason == corev1.PodReasonUnschedulable {
			return c.Message, true
		}
	}
	return "", false
}

// abandonedAwaitingRecovery reports whether pod is a scale-set worker that was
// externally deleted before any of its containers ran, and whose abandonment has not
// been adjudicated yet: the shape externallyDeletedBeforeTerminal excludes, routed to the
// force-cancel path, which concludes the run before re-running it.
//
// A worker its node's shutdown failed while still Pending is taken too, without the
// deletion mark, because nothing deletes it (LostToNodeShutdownBeforeStart), and so is one
// preempted or evicted before it started (disruptedBeforeStart).
//
// Otherwise three conditions narrow it:
//
//   - The AGC's own deletes are excluded by AnnotationDeletionReason. The reaper's
//     pending_deadline delete reaches the same recovery through reapHooks.recoverAbandoned,
//     which fires once per delete; without this exclusion the transient Failed it
//     publishes would be recovered a second time here.
//   - PodFailed is required. A pod still Pending is not being deleted at all, and a pod
//     that reached any other terminal phase published something to report.
//   - No container ever started. A worker deleted mid-run belongs to the disruption path.
func abandonedAwaitingRecovery(pod *corev1.Pod) bool {
	if _, handled := pod.Annotations[AnnotationEvictionHandledAt]; handled {
		return false
	}
	if LostToNodeShutdownBeforeStart(pod) {
		return true
	}
	if _, ok := disruptedBeforeStart(pod); ok {
		return true
	}
	if pod.DeletionTimestamp.IsZero() || deletedByAGC(pod) {
		return false
	}
	if pod.Status.Phase != corev1.PodFailed {
		return false
	}
	return !podEverStarted(pod)
}

// disruptedBeforeStart reports whether kube-scheduler preempted pod, or the kubelet
// evicted it, before any of its containers started, with the detection label for it. Its
// job never ran, so its run is still in progress and has to be concluded before a re-run.
func disruptedBeforeStart(pod *corev1.Pod) (string, bool) {
	if podEverStarted(pod) || deletedByAGC(pod) {
		return "", false
	}
	switch {
	case pod.Status.Phase == corev1.PodFailed && pod.Status.Reason == podReasonEvicted:
		return abandonedDetectionEvicted, true
	case PreemptedByScheduler(pod):
		return abandonedDetectionPreempted, true
	}
	return "", false
}

// abandonedDetectionOf names the seam that caught pod, a worker abandonedAwaitingRecovery took.
func abandonedDetectionOf(pod *corev1.Pod) string {
	if LostToNodeShutdownBeforeStart(pod) {
		return abandonedDetectionNodeLost
	}
	if detection, ok := disruptedBeforeStart(pod); ok {
		return detection
	}
	return abandonedDetectionDeleted
}

// placedBeforeLoss reports whether detection names a worker that was bound to a node when
// it was lost, rather than one that never got capacity.
func placedBeforeLoss(detection string) bool {
	switch detection {
	case abandonedDetectionNodeLost, abandonedDetectionPreempted, abandonedDetectionEvicted:
		return true
	}
	return false
}

// InFlightLister is implemented by a Target that can read the jobs its listener has
// provisioned a worker for and not seen conclude (scalesetlistener.GuardState.InFlight).
// It is optional: a Target without it leaves a stranded job unnamed.
type InFlightLister interface {
	InFlightJobs(ctx context.Context) ([]OrphanedWorker, error)
}

// runStartedOnSet reports whether a live worker of target's set has started a job of
// runID, as far as the listener's in-flight set records it. It answers without a GitHub
// call, and sees no job on another set or a GitHub-hosted runner, which runningJob does.
func (p *Provisioner) runStartedOnSet(ctx context.Context, target Target, workers scaleSetWorkerSet, runID string, log *slog.Logger) bool {
	lister, ok := target.(InFlightLister)
	if !ok {
		return false
	}
	inFlight, err := lister.InFlightJobs(ctx)
	if err != nil {
		log.Warn("could not read the set's in-flight jobs to check whether another job of the run is running", "error", err)
		return false
	}
	return workers.runStarted(runID, inFlight)
}

// strandedScaleSetJob names the job that podName's removal left with no runner, where
// another worker's runner started the job podName was created for.
//
// The set loses one runner and keeps every job, so some job goes unserved, and it is
// not podName's own. It is found by following the runners: the worker that started
// podName's job was created for a job of its own, which some other worker may have
// started in turn, until a job nobody started. That job's own worker is busy with
// another job, and the walk declines while any runner's start may be unrecorded
// (scaleSetWorkerSet.strandedJob), so a job a runner has just taken is not named;
// strandedJobFor registers that decline for one re-check.
//
// A worker's name is a hash of the job it was created for, so the walk reads that job,
// and the run identity to recover it by, from the listener's in-flight set; the
// started stamp has already replaced the worker's own identity annotations.
func (p *Provisioner) strandedScaleSetJob(ctx context.Context, target Target, workers scaleSetWorkerSet, podName string, log *slog.Logger) (OrphanedWorker, bool) {
	lister, ok := target.(InFlightLister)
	if !ok {
		return OrphanedWorker{}, false
	}
	inFlight, err := lister.InFlightJobs(ctx)
	if err != nil {
		log.Warn("could not read the set's in-flight jobs to name the job left without a runner", "error", err)
		return OrphanedWorker{}, false
	}
	job, ok := workers.strandedJob(target.Key().Name, podName, inFlight)
	// A force-cancel ends the whole run, so a stranded job sharing a run with a job a live
	// worker has started, such as another leg of one matrix, is left to GitHub's
	// unstarted-job timeout rather than recovered by ending that job.
	if ok && workers.runStarted(job.RunID, inFlight) {
		log.Info("the job left without a runner shares its run with a job another worker is running; not force-cancelling, which would end that job",
			"jobID", job.JobID, "runID", job.RunID)
		return OrphanedWorker{}, false
	}
	return job, ok
}
