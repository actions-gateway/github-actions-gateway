package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/actions-gateway/github-actions-gateway/githubapp/heartbeat"
)

// Disruptions of a worker whose runner has no job start recorded. Until its JobStarted is
// handled a worker's pod names the job it was created for, which is often not the job its
// runner took, so the disruption waits in the failure ledger's unstarted map, keyed by
// runner, and is recovered on the run the start names. Waiting delays no re-run: the
// re-run is parked until its run concludes, which takes longer. Design:
// docs/design/04-operational-flows.md, "A disruption before its worker's start".

// unstartedWait is how long a disruption waits for its runner's start before it is
// recovered as the job its worker was created for, counted from the later of the
// disruption and this process's first scan of the set, since a restarted AGC scans before
// its listener has polled. Design: docs/design/04-operational-flows.md, "A disruption
// before its worker's start", for why 5 minutes.
const unstartedWait = 5 * time.Minute

// unstartedWaitCap ends a wait however late the scan, inside the ledger entry's
// pendingRerunExpiryGrace, so the entry ends here and not in a silent prune.
const unstartedWaitCap = unstartedWait + pendingRerunExpiryGrace/2

// unstartedWorker is one disruption waiting for its runner's start. Every field past Cause
// is read off the worker's pod when it was claimed, since a drained pod is gone by the time
// the start comes.
type unstartedWorker struct {
	ExpiresAt   time.Time `json:"expiresAt"`
	DisruptedAt time.Time `json:"disruptedAt"`
	Cause       string    `json:"cause"`
	// Disruption is the worker pod's name.
	Disruption string `json:"disruption"`
	// Repository, RunID and Job are the identity of the job the worker was created for, ""
	// where the pod carried none.
	Repository string    `json:"repository,omitempty"`
	RunID      string    `json:"runID,omitempty"`
	Job        string    `json:"job,omitempty"`
	AssignedAt time.Time `json:"assignedAt"`
	// OwnLimit is the kubelet's message where the worker was evicted for its own limit.
	OwnLimit string `json:"ownLimit,omitempty"`
	extra    map[string]json.RawMessage
}

// pod rebuilds the worker pod as recovery reads it, for runner.
func (u *unstartedWorker) pod(namespace, runner string) *corev1.Pod {
	w := claimedWorker{Repository: u.Repository, RunID: u.RunID, Job: u.Job, Runner: runner, AssignedAt: u.AssignedAt}
	return w.pod(namespace, u.Disruption, "")
}

// recentStarts is every job start this process handled in the last two unstartedWaits, by
// set and runner, for a disruption whose recovery began before its start was handled. Its
// zero value is ready to use.
type recentStarts struct {
	mu   sync.Mutex
	jobs map[string]recentStart
}

type recentStart struct {
	job ScaleSetJob
	at  time.Time
}

func recentStartKey(set types.NamespacedName, runner string) string {
	return set.String() + "|" + runner
}

func (s *recentStarts) add(set types.NamespacedName, job ScaleSetJob, now time.Time) {
	if job.RunnerName == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.jobs == nil {
		s.jobs = map[string]recentStart{}
	}
	for k, r := range s.jobs {
		if now.Sub(r.at) > 2*unstartedWait {
			delete(s.jobs, k)
		}
	}
	s.jobs[recentStartKey(set, job.RunnerName)] = recentStart{job: job, at: now}
}

func (s *recentStarts) lookup(set types.NamespacedName, runner string) (ScaleSetJob, bool) {
	if runner == "" {
		return ScaleSetJob{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.jobs[recentStartKey(set, runner)]
	return r.job, ok
}

// withStart returns a copy of pod carrying job's start as MarkScaleSetJobStarted stamps it.
func withStart(ownerName string, pod *corev1.Pod, job ScaleSetJob) *corev1.Pod {
	out := pod.DeepCopy()
	if out.Annotations == nil {
		out.Annotations = map[string]string{}
	}
	out.Annotations[AnnotationStartedJobID] = job.JobID
	setIdentity(out.Annotations, startedRunIdentity(job, pod.Name == scaleSetPodName(ownerName, job.JobID)))
	return out
}

// setIdentity writes identity onto annotations, "" removing a key.
func setIdentity(annotations, identity map[string]string) {
	for k, v := range identity {
		if v == "" {
			delete(annotations, k)
		} else {
			annotations[k] = v
		}
	}
}

// awaitUnstarted records pod's claimed disruption to wait for its runner's start, and
// recovers it at once where the start was handled while it was being recorded. One the
// ledger cannot record is recovered as the job its worker was created for, and one whose
// record timed out is left to its open claim.
func (p *Provisioner) awaitUnstarted(ctx context.Context, target Target, spec *ResolvedSpec, log *slog.Logger, pod *corev1.Pod, cause, ownLimit string) <-chan struct{} {
	// The claim is held, so a stop that failed this write would skip the wait.
	ctx, cancel := uncancelled(ctx)
	defer cancel()
	runner := pod.Annotations[AnnotationRunnerName]
	now := p.nowFn().UTC()
	u := unstartedWorker{
		ExpiresAt: now.Add(unstartedWait + pendingRerunExpiryGrace), DisruptedAt: now, Cause: cause,
		Disruption: pod.Name, Repository: pod.Annotations[AnnotationRepository], RunID: pod.Annotations[AnnotationRunID],
		Job: pod.Annotations[annotationJobName], AssignedAt: pod.CreationTimestamp.UTC(), OwnLimit: ownLimit,
	}
	err := p.updateRerunLedger(ctx, target, func(l *rerunLedger, _ time.Time) bool {
		if e := l.Unstarted[runner]; e != nil && e.Disruption == pod.Name {
			return false
		}
		l.Unstarted[runner] = &u
		return true
	})
	if errors.Is(err, errLedgerTimedOut) {
		// Recovering it now would re-run a second job if the wait was recorded. The sweeper
		// ends the wait if it was, and starts it again from the claim if it was not.
		p.watchPendingReruns(target)
		p.watchInterrupted(target)
		log.Warn("recording a disrupted worker to wait for its runner's job start timed out; the sweeper finishes its recovery",
			"cause", cause, "runner", runner, "error", err)
		return closedChan()
	}
	if err != nil {
		log.Warn("could not record a disrupted worker to wait for its runner's job start; recovering it as the job it was created for",
			"cause", cause, "runner", runner, "error", err)
		return p.endingClaim(ctx, target, pod.Name, log, func(ctx context.Context) <-chan struct{} {
			return p.recoverAsCreated(ctx, target, spec, log, pod, cause, ownLimit)
		})
	}
	p.watchPendingReruns(target)
	log.Info("scale-set worker was disrupted before its runner's job start was handled; waiting for the start to learn which job it held",
		"cause", cause, "runner", runner, "wait", unstartedWait)
	// The start hook records the start before it reads the ledger, and this reads it after
	// the write, so one of the two sees the other.
	if job, ok := p.recentStarts.lookup(target.Key(), runner); ok {
		return p.startUnstarted(ctx, target, job)
	}
	return closedChan()
}

// takeUnstarted removes the disruption waiting for runner's start, reporting whether this
// caller removed it: the one that does recovers it. A removal that timed out can still have
// happened, and the disruption's open claim is then what recovers it.
func (p *Provisioner) takeUnstarted(ctx context.Context, target Target, runner string) (unstartedWorker, bool, error) {
	var u unstartedWorker
	taken := false
	err := p.updateRerunLedger(ctx, target, func(l *rerunLedger, _ time.Time) bool {
		e := l.Unstarted[runner]
		if taken = e != nil; taken {
			u = *e
			delete(l.Unstarted, runner)
		}
		return taken
	})
	if errors.Is(err, errLedgerTimedOut) {
		p.watchInterrupted(target)
	}
	return u, taken && err == nil, err
}

// startUnstarted recovers the disruption waiting for job's runner, where one is, on the
// run job names. The returned channel closes when the recovery finishes.
func (p *Provisioner) startUnstarted(ctx context.Context, target Target, job ScaleSetJob) <-chan struct{} {
	log := p.logForKey(target.Key())
	u, ok, err := p.takeUnstarted(ctx, target, job.RunnerName)
	switch {
	case err != nil:
		log.Warn("could not take a disrupted worker's wait for its job start; it is recovered when the wait ends",
			"runner", job.RunnerName, "error", err)
		return closedChan()
	case !ok:
		return closedChan()
	}
	podLog := log.With("podName", u.Disruption)
	return p.endingClaim(ctx, target, u.Disruption, podLog, func(ctx context.Context) <-chan struct{} {
		return p.recoverStarted(ctx, target, podLog, u, job)
	})
}

// recoverStarted recovers u, taken from its wait, on the run job names.
func (p *Provisioner) recoverStarted(ctx context.Context, target Target, podLog *slog.Logger, u unstartedWorker, job ScaleSetJob) <-chan struct{} {
	pod := withStart(target.Key().Name, u.pod(target.Key().Namespace, job.RunnerName), job)
	if err := p.retargetRecoveryClaim(ctx, target, u.Disruption, job); err != nil {
		podLog.Debug("could not record the started job on a disrupted worker's recovery claim", "jobID", job.JobID, "error", err)
	}
	spec, err := target.Resolve(ctx)
	if err != nil {
		podLog.Warn("could not resolve the set to recover a disrupted worker whose job start came; manual rerun may be required",
			"cause", u.Cause, "runID", job.RunID, "error", err)
		return closedChan()
	}
	podLog.Info("a disrupted worker's runner was seen starting a job; recovering that job's run",
		"cause", u.Cause, "jobID", job.JobID, "runID", pod.Annotations[AnnotationRunID])
	return p.recoverClaimed(ctx, target, spec, podLog, pod, u.Cause, u.OwnLimit)
}

// expireUnstarted ends the wait of the disruption waiting for runner's start. Where no start
// came, it is recovered as the job its worker was created for, unless another worker holds
// that job, which leaves no job its runner is known to have held.
func (p *Provisioner) expireUnstarted(ctx context.Context, target Target, runner string) <-chan struct{} {
	if job, ok := p.recentStarts.lookup(target.Key(), runner); ok {
		return p.startUnstarted(ctx, target, job)
	}
	key := target.Key()
	log := p.logForKey(key)
	u, ok, err := p.takeUnstarted(ctx, target, runner)
	if err != nil {
		log.Warn("could not end a disrupted worker's wait for its job start; the next sweep retries", "runner", runner, "error", err)
	}
	if !ok {
		return closedChan()
	}
	podLog := log.With("podName", u.Disruption)
	return p.endingClaim(ctx, target, u.Disruption, podLog, func(ctx context.Context) <-chan struct{} {
		return p.recoverNeverStarted(ctx, target, podLog, u, runner)
	})
}

// recoverNeverStarted recovers u, taken from a wait no start of runner's ended.
func (p *Provisioner) recoverNeverStarted(ctx context.Context, target Target, podLog *slog.Logger, u unstartedWorker, runner string) <-chan struct{} {
	key := target.Key()
	workers, err := p.liveScaleSetWorkers(ctx, target)
	switch {
	case err != nil:
		podLog.Warn("could not list the set's workers to check whether another one holds this worker's job; recovering it by its own run identity",
			"error", err)
	case workers.startedElsewhere(key.Name, u.Disruption):
		podLog.Info("no job start came for a disrupted worker's runner, and the job it was created for runs on another worker; nothing to re-run",
			"cause", u.Cause, "runner", runner, "runID", u.RunID)
		target.RecordEvent(corev1.EventTypeNormal, "EvictionRecoveryNoJobStarted", "RecoverEvictedWorker",
			fmt.Sprintf("worker pod %s was lost to %s before its runner %s was seen starting a job, and no start came within %s. The job it was created for runs on another worker, so nothing was re-run; if the runner held a job, re-run it by hand",
				u.Disruption, u.Cause, runner, unstartedWait))
		return closedChan()
	}
	spec, err := target.Resolve(ctx)
	if err != nil {
		podLog.Warn("could not resolve the set to recover a disrupted worker whose wait for its job start ended; manual rerun may be required",
			"cause", u.Cause, "runID", u.RunID, "error", err)
		return closedChan()
	}
	podLog.Info("no job start came for a disrupted worker's runner; recovering it as the job it was created for",
		"cause", u.Cause, "runner", runner, "runID", u.RunID, "waited", unstartedWait)
	return p.recoverClaimed(ctx, target, spec, podLog, u.pod(key.Namespace, runner), u.Cause, u.OwnLimit)
}

// sweepUnstarted ends every wait in l, target's ledger, that is over.
func (p *Provisioner) sweepUnstarted(ctx context.Context, target Target, l *rerunLedger) []<-chan struct{} {
	var done []<-chan struct{}
	now := p.nowFn()
	set := target.Key().String()
	for runner, u := range l.Unstarted {
		heartbeat.Stamp(ctx)
		from, scanned := p.startWaits.since(set, u.DisruptedAt)
		if scanned && !now.Before(from.Add(unstartedWait)) || !now.Before(u.DisruptedAt.Add(unstartedWaitCap)) {
			done = append(done, p.expireUnstarted(ctx, target, runner))
		}
	}
	return done
}

// since returns the later of t and this process's first scan of set, reporting false where
// it has not scanned set yet.
func (s *startWaitState) since(set string, t time.Time) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	scannedAt, ok := s.scannedAt[set]
	if ok && scannedAt.After(t) {
		t = scannedAt
	}
	return t, ok
}
