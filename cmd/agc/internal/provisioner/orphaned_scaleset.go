package provisioner

import (
	"context"
	"fmt"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Orphaned-worker recovery on the scale-set tier: the re-run for a worker that a
// preemption or an external deletion removed while the AGC was down, so that no arm of
// disruptionAwaitingRecovery ever listed its pod.
//
// The record that replaces the pod is the listener's in-flight set in the per-RunnerSet
// guard ConfigMap (scalesetlistener.GuardState.InFlight), which the reconciler reads
// and never writes: an entry that outlives its worker is a run whose worker went away
// unwatched. Its worker is the pod whose runner started the job
// (AnnotationStartedJobID), which need not be the pod created for it.
//
// The reading is sound only where the call sits in Reconcile: BEFORE the reaper, BEFORE
// the listener starts, and ONCE per process, because the live pod watch covers an entry
// this process made, so re-examining one can only misfire. The claim is taken on the
// first reconcile that reads the set at all, empty or not: keyed on the first non-empty
// read it would date the verdict after this process's own entries and adjudicate them.
// An entry a previous process made can already have been recovered, so the scan also
// consults the recovery-claim ledger.
//
// It reports cause="vanished" rather than guessing, and does not force-cancel first: a
// worker deleted before it started has its re-run refused by GitHub and dropped.
// Design: docs/design/04-operational-flows.md, "Why preemption deletes rather than
// evicts, and what that costs us" and "Why re-running a preempted job is not a double
// report".

// OrphanedWorker is one job a previous AGC process provisioned a worker for and never
// saw conclude — the identity half of a scalesetlistener.InFlightJob, taken as a
// provisioner-local type so this package does not depend on the listener's.
type OrphanedWorker struct {
	JobID      string
	Owner      string
	Repository string
	RunID      string
	// Started is the listener's record that some runner took the job.
	Started bool
	// AssignedAt is when the listener provisioned the job's worker.
	AssignedAt time.Time
}

// orphanScanState records which owners have already had their stored in-flight set
// adjudicated by this process. Bounded by the number of RunnerSets rather than by
// uptime, and deliberately in memory: it is a fact about this process, and a restart is
// exactly when the question deserves asking again.
type orphanScanState struct {
	mu   sync.Mutex
	seen map[string]bool
}

// claim reports whether key's scan is this caller's to run, and marks it taken.
func (s *orphanScanState) claim(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seen[key] {
		return false
	}
	if s.seen == nil {
		s.seen = map[string]bool{}
	}
	s.seen[key] = true
	return true
}

// release returns an owner's claim so a scan that could not read the cluster is retried
// rather than silently skipped for the life of the process.
func (s *orphanScanState) release(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.seen, key)
}

// RecoverOrphanedScaleSetWorkers triggers the automatic re-run for every job in inFlight
// whose worker no longer exists (scaleSetWorkerSet.serving), and is a no-op on every
// reconcile after the first for a given owner. inFlight is the set a previous process
// persisted; the caller reads it from the guard ConfigMap.
//
// Call it from the same place as RecoverEvictedScaleSetWorkers and BEFORE the reaper —
// the whole discriminator is whether the job's worker is still there, and the reaper is
// the one thing in this process that would remove a terminal one.
//
// It returns a done channel that closes once every recovery it started has finished, so
// a caller may block on it (tests) or ignore it (the reconciler, which must not stall a
// reconcile on GitHub). A returned error means the pod scan itself failed and no verdict
// was taken; the owner's claim is released so the next reconcile retries it.
func (p *Provisioner) RecoverOrphanedScaleSetWorkers(ctx context.Context, target Target, inFlight []OrphanedWorker) (<-chan struct{}, error) {
	key := target.Key()
	// Claimed ahead of the emptiness check, not behind it: the verdict is about
	// this process, and the caller reaches here before this process's listener starts,
	// so an empty set is the answer "nothing was inherited" rather than a reading still
	// to take. Claiming on the first non-empty set instead adjudicated an entry this
	// process's own listener had just added.
	if !p.orphanScans.claim(key.String()) {
		return closedChan(), nil
	}
	if len(inFlight) == 0 {
		return closedChan(), nil
	}
	log := p.logForKey(key)

	workers, err := p.liveScaleSetWorkers(ctx, target)
	if err != nil {
		p.orphanScans.release(key.String())
		return closedChan(), err
	}

	spec, err := target.Resolve(ctx)
	if err != nil {
		p.orphanScans.release(key.String())
		return closedChan(), fmt.Errorf("provisioner: resolve provisioning spec for orphaned-worker recovery: %w", err)
	}

	// One read for the whole set, rather than a claim lookup per entry. An unreadable
	// ledger answers "unclaimed": leaving a lost worker un-re-run is the worse of the
	// two failures here.
	candidates := make(map[string]bool, len(inFlight))
	for _, w := range inFlight {
		if !workers.serving(key.Name, w.JobID) {
			candidates[w.JobID] = true
		}
	}
	claimed := p.recoveryAlreadyClaimed(ctx, target, candidates)

	var recoveries []<-chan struct{}
	for _, w := range inFlight {
		if !candidates[w.JobID] {
			continue
		}
		podName := scaleSetPodName(key.Name, w.JobID)
		if claimed[w.JobID] {
			log.Debug("an unconcluded job's worker is gone but its disruption was already recovered; not re-running",
				"podName", podName, "jobID", w.JobID, "runID", w.RunID)
			continue
		}
		podLog := log.With("podName", podName, "jobID", w.JobID)
		podLog.Warn("worker pod for an unconcluded job was gone when this AGC started; its run lost its worker unobserved",
			"runID", w.RunID)
		target.RecordEvent(corev1.EventTypeWarning, "OrphanedWorkerRecovered", "RecoverOrphanedWorker",
			fmt.Sprintf("the worker for job %s was gone when this controller started and the job never concluded, so run %s is being recovered; the disruption's cause was lost with the pod", w.JobID, w.RunID))
		recoveries = append(recoveries,
			p.handleEviction(ctx, target, w.Owner, w.Repository, w.RunID, podLog,
				spec.MaxEvictionRetries, spec.EvictionRetryDelay, evictionTierScaleSet, recoveryCauseVanished,
				rerunDisruption{key: podName, assignedAt: w.AssignedAt}))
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

// scaleSetWorkerSet is the live scale-set worker pods of one owner, by name, with the
// jobs their runners have started (AnnotationStartedJobID).
type scaleSetWorkerSet struct {
	started     map[string]string // pod name -> started job ID, "" where none is recorded
	startedJobs map[string]bool   // job IDs some live worker's runner has started
	idle        int               // workers not terminal or deleting whose runner has started no job
	idlePods    map[string]bool   // the pods idle counts, by name
	unrecorded  int               // idle workers already Running, whose runner may have started a job not yet stamped
}

// serving reports whether a live worker is running jobID. That is the worker whose
// runner started it, wherever that worker was created: GitHub gives a scale-set job to
// whichever runner asks first, so the pod named for jobID can have run another job and
// gone, or be running one now. With no start recorded for jobID, the worker
// created for it stands in for it while it is still listed: the job is queued, and that
// worker, or another whose runner has started nothing, may yet take it. With that worker
// gone and no start recorded, the job's worker is taken to be the one that vanished.
func (s scaleSetWorkerSet) serving(ownerName, jobID string) bool {
	if s.startedJobs[jobID] {
		return true
	}
	started, live := s.started[scaleSetPodName(ownerName, jobID)]
	return live && (started == "" || s.idle > 0)
}

// startedElsewhere reports whether a worker other than podName has started the job
// podName was created for. A worker's started job names the pod minted for it through
// scaleSetPodName, so this needs no job ID off podName itself.
func (s scaleSetWorkerSet) startedElsewhere(ownerName, podName string) bool {
	return s.holderOf(ownerName, podName) != ""
}

// strandedJob follows podName's lost runner to the job left with none: the worker whose
// runner started the job podName was created for, then the job that worker was created
// for, and so on to a job no live worker started and the listener has not seen started.
// inFlight maps a worker to the job it was created for. ok is false where the walk
// leaves the listed workers or the in-flight set, which an absent record or a concluded
// job makes it do, and where the job it ends at was started on a worker since removed:
// a finished job's pod can be deleted before the listener saves its record's removal,
// with completedPodTTL at zero, and only the record's start says it ran.
//
// It is also false while any worker is Running with no start recorded. The listener
// stamps a start only once its JobStarted arrives, so such a runner may already hold
// the job the walk would end at, and cancelling that job's run would end a live job.
func (s scaleSetWorkerSet) strandedJob(ownerName, podName string, inFlight []OrphanedWorker) (OrphanedWorker, bool) {
	if s.unrecorded > 0 {
		return OrphanedWorker{}, false
	}
	createdFor := make(map[string]OrphanedWorker, len(inFlight))
	for _, w := range inFlight {
		createdFor[scaleSetPodName(ownerName, w.JobID)] = w
	}
	minted := podName
	for range len(s.started) {
		holder := s.holderOf(ownerName, minted)
		if holder == "" {
			return OrphanedWorker{}, false
		}
		job, ok := createdFor[holder]
		if !ok {
			return OrphanedWorker{}, false
		}
		if !s.startedJobs[job.JobID] {
			if job.Started {
				// Some runner took it and its worker is gone: the job finished, or was
				// lost with its worker, and its record has not been retired yet.
				return OrphanedWorker{}, false
			}
			return job, true
		}
		minted = holder
	}
	return OrphanedWorker{}, false
}

// runStarted reports whether a live worker's runner has started a job of runID, as far
// as inFlight records the runs of the started jobs.
func (s scaleSetWorkerSet) runStarted(runID string, inFlight []OrphanedWorker) bool {
	for _, w := range inFlight {
		if w.RunID == runID && s.startedJobs[w.JobID] {
			return true
		}
	}
	return false
}

// holderOf returns the worker whose runner started the job minted was created for, or
// "" where none did.
func (s scaleSetWorkerSet) holderOf(ownerName, minted string) string {
	for name, jobID := range s.started {
		if name != minted && jobID != "" && scaleSetPodName(ownerName, jobID) == minted {
			return name
		}
	}
	return ""
}

// idleBesides reports whether a worker other than podName could still be given a job.
// podName is left out because a disrupted pod can read as idle while it is still listed:
// kube-scheduler stamps a preemption victim's condition before it deletes it.
func (s scaleSetWorkerSet) idleBesides(podName string) bool {
	n := s.idle
	if s.idlePods[podName] {
		n--
	}
	return n > 0
}

// liveScaleSetWorkers lists this owner's scale-set worker pods, in any phase. One List
// answers a whole in-flight set, rather than a Get per entry.
//
// It goes through the uncached reader, unlike the disruption scan's own List: here the
// verdict is driven by a pod NOT being listed, so an informer cache that has not caught
// up would read as every worker in the set having been disrupted. Once per process per
// set, so the uncached read costs nothing in steady state. Recovery of a never-started
// worker reads it too, once per recovered pod, and so does each stranded-job re-check
// (sweepStrandedRechecks), once per sweep tick while one waits.
func (p *Provisioner) liveScaleSetWorkers(ctx context.Context, target Target) (scaleSetWorkerSet, error) {
	key := target.Key()
	selector := map[string]string{LabelAcquisitionProtocol: AcquisitionProtocolScaleSet}
	for k, v := range target.PodOwnerLabels() {
		selector[k] = v
	}
	var pods corev1.PodList
	if err := p.liveReader().List(ctx, &pods,
		client.InNamespace(key.Namespace),
		client.MatchingLabels(selector),
	); err != nil {
		return scaleSetWorkerSet{}, fmt.Errorf("provisioner: list scale-set worker pods: %w", err)
	}
	set := scaleSetWorkerSet{
		started:     make(map[string]string, len(pods.Items)),
		startedJobs: make(map[string]bool, len(pods.Items)),
		idlePods:    make(map[string]bool, len(pods.Items)),
	}
	for i := range pods.Items {
		jobID := pods.Items[i].Annotations[AnnotationStartedJobID]
		set.started[pods.Items[i].Name] = jobID
		if jobID != "" {
			set.startedJobs[jobID] = true
		} else if canTakeAJob(&pods.Items[i]) {
			set.idle++
			set.idlePods[pods.Items[i].Name] = true
			if pods.Items[i].Status.Phase == corev1.PodRunning {
				set.unrecorded++
			}
		}
	}
	return set, nil
}

// canTakeAJob reports whether a worker's runner can still be given a job: the pod is
// neither terminal, being deleted, nor marked a disruption target. The last covers a
// preemption victim, whose condition is stamped before its delete.
func canTakeAJob(pod *corev1.Pod) bool {
	if pod.DeletionTimestamp != nil {
		return false
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.DisruptionTarget && c.Status == corev1.ConditionTrue {
			return false
		}
	}
	return pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed
}
