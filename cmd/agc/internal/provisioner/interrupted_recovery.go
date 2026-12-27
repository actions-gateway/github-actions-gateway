package provisioner

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/actions-gateway/github-actions-gateway/githubapp/heartbeat"
)

// Finishing a recovery whose process stopped between claiming the disruption and
// recording the outcome. The claim turns every later detection away, so it carries what
// the recovery needs until the recovery ends. Design:
// docs/design/04-operational-flows.md, "A recovery its process did not finish".

const (
	// interruptedGrace is how old an open claim is before another process finishes it. It
	// only saves work: the reservation is keyed by worker pod, so two processes finishing
	// one recovery share a slot.
	interruptedGrace = time.Minute
	// interruptedWatch is how long after a set's first reconcile its claims are read. A
	// rollout starts the new AGC before it stops the old one, which can still claim.
	interruptedWatch = 10 * time.Minute
	// claimEndBudget bounds the write that ends a claim.
	claimEndBudget = 30 * time.Second
)

// claimedWorker is what recovery reads off a claimed worker's pod, which can be gone
// before the recovery is finished.
type claimedWorker struct {
	Repository string    `json:"repository,omitempty"`
	RunID      string    `json:"runID,omitempty"`
	Job        string    `json:"job,omitempty"`
	Runner     string    `json:"runner,omitempty"`
	AssignedAt time.Time `json:"assignedAt"`
	// OwnLimit is the kubelet's message where the worker was evicted for its own limit.
	OwnLimit string `json:"ownLimit,omitempty"`
}

func claimedWorkerOf(pod *corev1.Pod) *claimedWorker {
	return &claimedWorker{
		Repository: pod.Annotations[AnnotationRepository], RunID: pod.Annotations[AnnotationRunID],
		Job: pod.Annotations[annotationJobName], Runner: pod.Annotations[AnnotationRunnerName],
		AssignedAt: pod.CreationTimestamp.UTC(), OwnLimit: ownLimitEviction(pod),
	}
}

// pod rebuilds the worker pod name as recovery reads it. startedJobID is "" where no start
// was recorded.
func (w claimedWorker) pod(namespace, name, startedJobID string) *corev1.Pod {
	annotations := map[string]string{}
	setIdentity(annotations, map[string]string{
		AnnotationRunID: w.RunID, AnnotationRepository: w.Repository, annotationJobName: w.Job,
		AnnotationRunnerName: w.Runner, AnnotationStartedJobID: startedJobID,
	})
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: namespace, Annotations: annotations,
		CreationTimestamp: metav1.NewTime(w.AssignedAt),
	}}
}

// interruptedRecoveries is the claims this process is recovering, and the sets it checks
// for claims left open by another process or by a ledger update of its own that timed out.
// Its zero value is ready to use.
type interruptedRecoveries struct {
	mu sync.Mutex
	// running counts recoveries by set and worker pod.
	running map[string]int
	watched map[types.NamespacedName]interruptedSet
}

type interruptedSet struct {
	target Target
	until  time.Time
}

func claimKey(set types.NamespacedName, podName string) string { return set.String() + "|" + podName }

func (r *interruptedRecoveries) begin(key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.running == nil {
		r.running = map[string]int{}
	}
	r.running[key]++
}

func (r *interruptedRecoveries) end(key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.running[key]--; r.running[key] <= 0 {
		delete(r.running, key)
	}
}

func (r *interruptedRecoveries) isRunning(key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.running[key] > 0
}

// snapshot copies the watched sets and the running recoveries.
func (r *interruptedRecoveries) snapshot() (sets []interruptedSet, running map[string]bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range r.watched {
		sets = append(sets, s)
	}
	running = make(map[string]bool, len(r.running))
	for key := range r.running {
		running[key] = true
	}
	return sets, running
}

// watchInterrupted has the interrupted-recovery sweep read target's claims for
// interruptedWatch.
func (p *Provisioner) watchInterrupted(target Target) {
	r := &p.interrupted
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.watched == nil {
		r.watched = map[types.NamespacedName]interruptedSet{}
	}
	r.watched[target.Key()] = interruptedSet{target: target, until: p.nowFn().Add(interruptedWatch)}
}

// unwatch removes set unless it was watched again since the sweep read until.
func (r *interruptedRecoveries) unwatch(set types.NamespacedName, until time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.watched[set].until.Equal(until) {
		delete(r.watched, set)
	}
}

// endingClaim runs start, the recovery of the claimed worker podName, and drops what the
// claim held for another process to finish it once the returned channel's recovery ends.
// start's context is uncancelled, or an AGC told to stop would give the recovery up and end
// the claim.
func (p *Provisioner) endingClaim(ctx context.Context, target Target, podName string, log *slog.Logger, start func(context.Context) <-chan struct{}) <-chan struct{} {
	key := claimKey(target.Key(), podName)
	p.interrupted.begin(key)
	sctx, cancel := uncancelled(ctx)
	defer cancel()
	recovered := start(sctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer p.interrupted.end(key)
		<-recovered
		ectx, cancel := context.WithTimeout(context.WithoutCancel(ctx), claimEndBudget)
		defer cancel()
		if err := p.endRecoveryClaim(ectx, target, podName); err != nil {
			log.Warn("could not record that a disrupted worker's recovery ended; another process may repeat it", "error", err)
		}
	}()
	return done
}

// uncancelled is ctx with its deadline and without its cancellation.
func uncancelled(ctx context.Context) (context.Context, context.CancelFunc) {
	if deadline, ok := ctx.Deadline(); ok {
		return context.WithDeadline(context.WithoutCancel(ctx), deadline)
	}
	return context.WithCancel(context.WithoutCancel(ctx))
}

func (p *Provisioner) endRecoveryClaim(ctx context.Context, target Target, podName string) error {
	return p.updateRecoveryClaims(ctx, target, func(ledger *recoveryClaimLedger, _ time.Time) (bool, error) {
		c, held := ledger.Claims[podName]
		if !held || c.Worker == nil {
			return false, nil
		}
		c.Worker = nil
		ledger.Claims[podName] = c
		return true, nil
	})
}

// sweepInterruptedRecoveries finishes every recovery another process claimed in a watched
// set and did not end, returning one done channel per recovery it resumed.
func (p *Provisioner) sweepInterruptedRecoveries(ctx context.Context) []<-chan struct{} {
	var resumed []<-chan struct{}
	// Taken ahead of the claims, so one that ends in between is not read as abandoned.
	sets, running := p.interrupted.snapshot()
	for _, set := range sets {
		heartbeat.Stamp(ctx)
		key := set.target.Key()
		log := p.logForKey(key)
		claims, err := p.readRecoveryClaims(ctx, set.target)
		if err != nil {
			log.Warn("could not read the recovery claims for recoveries another process left unfinished; will retry", "error", err)
			continue
		}
		done, remaining, err := p.resumeClaims(ctx, set.target, claims, running, log)
		if err != nil {
			log.Warn("could not read the failure ledger for recoveries another process left unfinished; will retry", "error", err)
			continue
		}
		resumed = append(resumed, done...)
		if !remaining && !p.nowFn().Before(set.until) {
			p.interrupted.unwatch(key, set.until)
		}
	}
	return resumed
}

// resumeClaims resumes each open claim in claims that no recovery in this process holds.
// remaining reports one left for a later sweep.
func (p *Provisioner) resumeClaims(ctx context.Context, target Target, claims *recoveryClaimLedger, running map[string]bool, log *slog.Logger) (resumed []<-chan struct{}, remaining bool, err error) {
	var l *rerunLedger
	for podName, c := range claims.Claims {
		heartbeat.Stamp(ctx)
		key := claimKey(target.Key(), podName)
		if c.Worker == nil || running[key] || p.interrupted.isRunning(key) {
			continue
		}
		if p.nowFn().Sub(c.ClaimedAt) < interruptedGrace {
			remaining = true
			continue
		}
		if l == nil {
			if l, _, err = p.readRerunLedger(ctx, target); err != nil {
				return resumed, true, err
			}
		}
		podLog := log.With("podName", podName)
		if l.awaitsStart(podName) {
			// The unstarted sweep ends the wait and the claim with it.
			continue
		}
		if l.holdsDisruption(podName) {
			if err := p.endRecoveryClaim(ctx, target, podName); err != nil {
				podLog.Warn("could not record that a disrupted worker's recovery ended; will retry", "error", err)
				remaining = true
			}
			continue
		}
		done, err := p.resumeClaim(ctx, target, podName, c, podLog)
		if err != nil {
			podLog.Warn("could not resume a disrupted worker's recovery that another process left unfinished; will retry", "error", err)
			remaining = true
			continue
		}
		resumed = append(resumed, done)
	}
	return resumed, remaining, nil
}

// resumeClaim recovers the worker of c, an open claim no process is recovering. The
// out-of-memory and abandoned arms act on more of the pod than the claim holds, so a
// worker of theirs whose pod is gone is recovered as one that vanished.
func (p *Provisioner) resumeClaim(ctx context.Context, target Target, podName string, c recoveryClaim, log *slog.Logger) (<-chan struct{}, error) {
	key := target.Key()
	spec, err := target.Resolve(ctx)
	if err != nil {
		return nil, fmt.Errorf("provisioner: resolve provisioning spec for eviction recovery: %w", err)
	}
	log.Info("resuming a disrupted worker's recovery that another process claimed and did not finish",
		"cause", c.Cause, "runID", c.Worker.RunID, "claimedAt", c.ClaimedAt.UTC().Format(time.RFC3339))
	d := disruptedScaleSetWorker{pod: c.Worker.pod(key.Namespace, podName, c.JobID), cause: c.Cause}
	if c.Cause != recoveryCauseOOM && c.Cause != recoveryCauseAbandoned {
		pod, waits := p.resolveStart(key, d.pod)
		d.pod = pod
		return p.recoverHeld(ctx, target, spec, log, d, waits, c.Worker.OwnLimit), nil
	}
	var live corev1.Pod
	switch err := p.liveReader().Get(ctx, types.NamespacedName{Namespace: key.Namespace, Name: podName}, &live); {
	case apierrors.IsNotFound(err):
	case err != nil:
		return nil, fmt.Errorf("provisioner: get claimed worker pod %s: %w", podName, err)
	default:
		delete(live.Annotations, AnnotationEvictionHandledAt)
		if judged, ok := judgeScaleSetDisruption(log, &live); ok && judged.cause == c.Cause {
			return p.recoverHeld(ctx, target, spec, log, judged, false, ""), nil
		}
	}
	d.cause = recoveryCauseVanished
	return p.recoverHeld(ctx, target, spec, log, d, false, ""), nil
}

// awaitsStart reports whether podName's disruption waits in l for its runner's start.
func (l *rerunLedger) awaitsStart(podName string) bool {
	for _, u := range l.Unstarted {
		if u != nil && u.Disruption == podName {
			return true
		}
	}
	return false
}

// holdsDisruption reports whether l records podName's disruption as reserved, parked, or
// waiting for capacity, which is where its recovery no longer needs the claim.
func (l *rerunLedger) holdsDisruption(podName string) bool {
	if l.reservedDisruption(podName) {
		return true
	}
	for _, a := range l.Abandoned {
		if a != nil && a.Disruption == podName {
			return true
		}
	}
	return false
}

// reservedDisruption reports whether l records a re-run for podName's disruption, parked or
// already made.
func (l *rerunLedger) reservedDisruption(podName string) bool {
	for _, r := range l.Reruns {
		if r == nil {
			continue
		}
		for _, a := range r.Attempts {
			if a != nil && slices.Contains(a.Disruptions, podName) {
				return true
			}
		}
	}
	for _, e := range l.Pending {
		if e != nil && (e.Disruption == podName || slices.ContainsFunc(e.Workers, func(w killedWorker) bool { return w.Disruption == podName })) {
			return true
		}
	}
	return false
}
