package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/actions-gateway/github-actions-gateway/agc/internal/provisioner"
	"github.com/actions-gateway/github-actions-gateway/api/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Worker-capacity conditions on the v2 RunnerSet: the namespace-ResourceQuota ladder
// (WorkerQuotaPressure/Exceeded, core in worker_quota.go), the scheduler's verdict
// (WorkersUnschedulable, core in workers_unschedulable.go), and the kubelet's startup
// verdict (WorkersNotStarting), which v1 computes and does not publish. All are
// advisory: none gates Ready.

// applyWorkerCapacityConditions computes and merges the WorkerQuota ladder and the
// WorkersUnschedulable and WorkersNotStarting conditions onto the RunnerSet status,
// emitting a Warning Event only on a False→True transition. tmpl supplies the quota
// footprint and gw the cluster facts the capacity gate depends on.
//
// It returns the soonest re-check any signal needs (0 = none) for the caller to fold
// into RequeueAfter. The Pod watch fires on phase changes only, and two signals move
// without one: a Pending pod crossing its scheduling grace, and a bound pod that has
// yet to declare a startup verdict.
func (r *RunnerSetReconciler) applyWorkerCapacityConditions(ctx context.Context, rs *v2.RunnerSet, tmpl *v2.RunnerTemplateSpec, gw *v2.ActionsGateway) time.Duration {
	wq := r.evalRunnerSetWorkerQuota(ctx, rs, tmpl)
	meta.SetStatusCondition(&rs.Status.Conditions, metav1.Condition{
		Type:               v2.ConditionWorkerQuotaPressure,
		Status:             boolConditionStatus(wq.pressure),
		Reason:             wq.pressureReason,
		Message:            wq.pressureMessage,
		ObservedGeneration: rs.Generation,
	})
	meta.SetStatusCondition(&rs.Status.Conditions, metav1.Condition{
		Type:               v2.ConditionWorkerQuotaExceeded,
		Status:             boolConditionStatus(wq.exceeded),
		Reason:             wq.exceededReason,
		Message:            wq.exceededMessage,
		ObservedGeneration: rs.Generation,
	})

	unsched := r.evalRunnerSetWorkersUnschedulable(ctx, rs)
	wasUnsched := meta.IsStatusConditionTrue(rs.Status.Conditions, v2.ConditionWorkersUnschedulable)
	meta.SetStatusCondition(&rs.Status.Conditions, metav1.Condition{
		Type:               v2.ConditionWorkersUnschedulable,
		Status:             boolConditionStatus(unsched.unschedulable),
		Reason:             unsched.reason,
		Message:            unsched.message,
		ObservedGeneration: rs.Generation,
	})
	if unsched.unschedulable && !wasUnsched {
		r.recordEvent(rs, corev1.EventTypeWarning, "WorkersUnschedulable", "Reconcile", "%s", unsched.message)
	}

	r.applyWorkersNotStartingCondition(rs, unsched)

	gateRecheck := r.applyCapacityGateCondition(ctx, rs, unsched, gw)
	// startupRecheck is folded in HERE rather than only inside the gate. A bound
	// worker pod that has not resolved either way changes no phase, and the Pod watch
	// drops phase-less updates, so on an ungated set — the default — this is what comes
	// back to publish or clear WorkersNotStarting. The scale-set path has no baseline
	// re-check of its own. The gate adds the same re-check on its own path; soonest
	// makes the overlap free.
	return soonest(soonest(unsched.requeueAfter, startupRecheck(unsched)), gateRecheck)
}

// applyWorkersNotStartingCondition publishes the kubelet's startup verdict as its own
// advisory condition, emitting a Warning Event only on a False->True transition. It
// is published whether or not the set opted into spec.capacityGate: the fact is an
// observation, not a decision, and an ungated set would otherwise report nothing
// between the kubelet's verdict and the reaper's WorkerPodStuckPending Event.
//
// Set False rather than removed when clear, like WorkersUnschedulable and unlike
// WorkerCapacityDeclined: absence means "this set has no gate" there and nothing
// here, where every set is evaluated.
func (r *RunnerSetReconciler) applyWorkersNotStartingCondition(rs *v2.RunnerSet, unsched workersUnschedulable) {
	notStarting := len(unsched.notStartingPods) > 0
	reason := v2.ReasonWorkersStarting
	message := "no worker pod is bound to a node and failing to start"
	if notStarting {
		reason = v2.ReasonPodsNotStarting
		message = notStartingObservation(unsched.notStartingPods)
	}
	was := meta.IsStatusConditionTrue(rs.Status.Conditions, v2.ConditionWorkersNotStarting)
	meta.SetStatusCondition(&rs.Status.Conditions, metav1.Condition{
		Type:               v2.ConditionWorkersNotStarting,
		Status:             boolConditionStatus(notStarting),
		Reason:             reason,
		Message:            message,
		ObservedGeneration: rs.Generation,
	})
	if notStarting && !was {
		r.recordEvent(rs, corev1.EventTypeWarning, "WorkersNotStarting", "Reconcile", "%s", message)
	}
}

// soonest returns the earliest non-zero of two re-check intervals (0 = none), so a
// caller can fold several independent "look again at" answers into one RequeueAfter.
func soonest(a, b time.Duration) time.Duration {
	if a == 0 || (b != 0 && b < a) {
		return b
	}
	return a
}

// applyCapacityGateCondition publishes the WorkerCapacityDeclined condition, which
// the admission ladder's placeability rung reads back instead of re-deriving the
// verdict. It returns the re-check interval the gate's signal needs (0 = none).
//
// Every mode is fed the WorkersUnschedulable evaluation the caller just computed, not
// a second pod list, so the two cannot disagree within one reconcile. A set that did
// not opt in has the condition removed, not published False: its presence is the
// "this set has a capacity gate" signal, and opting out leaves no stale alarm.
func (r *RunnerSetReconciler) applyCapacityGateCondition(ctx context.Context, rs *v2.RunnerSet, unsched workersUnschedulable, gw *v2.ActionsGateway) time.Duration {
	mode := runnerSetCapacityGateMode(rs)
	if mode == v2.CapacityGateModeOff {
		meta.RemoveStatusCondition(&rs.Status.Conditions, v2.ConditionWorkerCapacityDeclined)
		return 0
	}

	declined, reason, message, recheck := r.evalCapacityGate(ctx, mode, unsched, gw)

	// The latch: a not-declined verdict reached only because the stuck pods
	// are gone — the reaper deleted the gate's own evidence — retains the decline
	// instead of clearing it. Clearing here is what §9e measured as the no-op: on
	// the scale-set tier it restored the full advertisement every deadline window,
	// so a burst of N wasted claims stayed N. The latched reason is what the two
	// rung forms read to admit exactly one probe job; the pod that job produces is
	// the evidence that resolves the latch, in whichever direction it lands.
	prev := meta.FindStatusCondition(rs.Status.Conditions, v2.ConditionWorkerCapacityDeclined)
	if !declined && capacityGateLatchHolds(prev, reason, unsched) {
		declined = true
		reason = v2.ReasonAwaitingProbe
		message = latchedCapacityMessage(prev)
		// Nothing re-triggers a reconcile when a probe pod binds but stays Pending
		// (image pull) — the Pod watch fires on phase changes only — so the latched
		// state polls at the same cadence the elastic signal already uses, or faster
		// while a bound probe has yet to declare itself.
		recheck = soonest(autoscalerVerdictRecheck, startupRecheck(unsched))
	}

	wasDeclined := prev != nil && prev.Status == metav1.ConditionTrue
	meta.SetStatusCondition(&rs.Status.Conditions, metav1.Condition{
		Type:               v2.ConditionWorkerCapacityDeclined,
		Status:             boolConditionStatus(declined),
		Reason:             reason,
		Message:            message,
		ObservedGeneration: rs.Generation,
	})
	// Warning on the False→True transition only. It deliberately duplicates the
	// WorkersUnschedulable Event's underlying fact, because it reports a different
	// consequence — this set has STOPPED taking jobs — and that is the moment an
	// operator needs to know about, not the stuck pod that preceded it.
	if declined && !wasDeclined {
		r.recordEvent(rs, corev1.EventTypeWarning, "WorkerCapacityDeclined", "Reconcile", "%s", message)
	}
	return recheck
}

// capacityGateLatchHolds reports whether a fresh not-declined verdict must instead
// retain the previous decline as the latched AwaitingProbe state. All four must hold:
//
//   - The condition is currently True (a live decline, or an already-held latch).
//   - The gate evaluated and found capacity (reason CapacityAvailable). An unsupported
//     mode's fail-open is not a capacity verdict and must not latch.
//   - No stuck pod exists. Not-declined with stuck pods present is the autoscaler's
//     own answer, and fail-open owns it. A not-starting pod declines outright, so a
//     fresh CapacityAvailable means none is present.
//   - No worker pod has started since the condition became True, whenever the pod
//     was created. A container start, not a bind, is what releases: a probe pod binds
//     within a second and only reveals seconds later that it cannot start. A pod that
//     starts has necessarily bound, so this costs a healthy probe only that gap.
//
// Holding on absence of evidence is safe because the latch never closes intake: its
// floor is one probe job per deadline window, so a wrong hold throttles a tenant and
// never starves one. Design: docs/design/04-operational-flows.md §4.2, step 2a.
func capacityGateLatchHolds(prev *metav1.Condition, freshReason string, unsched workersUnschedulable) bool {
	if prev == nil || prev.Status != metav1.ConditionTrue {
		return false
	}
	if freshReason != v2.ReasonCapacityAvailable {
		return false
	}
	if len(unsched.stuckPods) > 0 {
		return false
	}
	return !unsched.lastStartedAt.After(prev.LastTransitionTime.Time)
}

// latchedCapacityMessage carries the reaped verdict into the latched condition, so
// the operator still sees WHICH signal declined after its pod is gone. A latch
// re-published over itself keeps its message rather than re-wrapping it.
func latchedCapacityMessage(prev *metav1.Condition) string {
	if prev.Reason == v2.ReasonAwaitingProbe {
		return prev.Message
	}
	return fmt.Sprintf("job intake is limited to one probe job per pending-pod deadline window: "+
		"the declined worker pods were reaped before capacity returned (%s: %s); the gate reopens when a worker pod starts",
		prev.Reason, truncate(prev.Message, 200))
}

// evalCapacityGate resolves an enabled gate to a verdict, the condition reason and
// message that explain it, and the re-check interval its signal needs. The mode is
// the tenant's; the signal is chosen from the platform operator's cluster fact on gw,
// so no tenant value can gate on the scheduler's verdict where a node may still
// arrive. An unrecognized mode fails open: the CRDs ship as their own chart, so a
// newer CRD's mode can reach an older AGC, and guessing an implemented mode would
// apply semantics the operator did not ask for. Design:
// docs/design/04-operational-flows.md §4.2, step 2a, "Two inputs, from two parties".
func (r *RunnerSetReconciler) evalCapacityGate(ctx context.Context, mode string, unsched workersUnschedulable, gw *v2.ActionsGateway) (declined bool, reason, message string, recheck time.Duration) {
	if mode != v2.CapacityGateModeObserve {
		// Nothing is evaluated, so nothing is worth coming back for either.
		return false, v2.ReasonGateModeUnsupported, fmt.Sprintf(
			"capacity gate mode %q is not implemented by this AGC; job intake is not gated", mode), 0
	}
	// A bound worker pod that has not yet resolved either way is invisible to the Pod
	// watch, so every verdict below carries the re-check that will notice when it does.
	defer func() { recheck = soonest(recheck, startupRecheck(unsched)) }()

	// The kubelet's verdict comes first, and comes before the cluster fact splits the
	// other two signals, because it is the one signal no autoscaler can answer: these
	// pods are already placed, so nothing about a new node changes whether their image
	// resolves. Gating on it is sound on an elastic cluster and a fixed one alike.
	if len(unsched.notStartingPods) > 0 {
		return true, v2.ReasonPodsNotStarting, notStartingMessage(unsched.notStartingPods), 0
	}
	if gatewayNodeAutoscaling(gw) == v2.NodeAutoscalingAbsent {
		// The operator asserts nothing will add a node, so the scheduler's verdict is
		// final and a stuck pod is pure waste.
		if unsched.unschedulable {
			return true, v2.ReasonPodsUnschedulable, "job intake is gated: " + unsched.message, 0
		}
		return false, v2.ReasonCapacityAvailable,
			"the cluster can place this runner set's worker pods; job intake is not gated", 0
	}
	// A node may still arrive, so only the autoscaler's own declination proves one is
	// not coming. This is also the default, and it is the safe one: it can only ever
	// under-gate relative to the scheduler's verdict.
	return r.evalAutoscalerVerdictGate(ctx, unsched)
}

// startupVerdictRecheck is how often a gated set re-reads a bound worker pod that is
// still Pending with no startup verdict either way. The Pod watch drops updates that
// change no phase, and entering ImagePullBackOff changes none, so without the
// re-check the gate would learn of an unpullable image at the pendingPodDeadline
// reap. It is a third of the elastic path's interval because it re-reads a pod list
// the reconcile already holds, where that path spends uncached Event reads per stuck
// pod. The kubelet reaches its verdict about 2s after the pod is created (measured
// on kind), so this interval is what bounds how long intake continues past it.
// Recovery needs no re-check: a pod that starts changes phase and a reaped one is
// deleted, and the watch delivers both.
const startupVerdictRecheck = 10 * time.Second

// startupRecheck returns the re-check a not-yet-decided bound worker pod needs, or 0
// when every bound pod has already resolved one way or the other.
func startupRecheck(unsched workersUnschedulable) time.Duration {
	if unsched.startupPending {
		return startupVerdictRecheck
	}
	return 0
}

// notStartingObservation renders the kubelet's startup verdict as a plain observation:
// how many worker pods bound and failed to start, and each one's own waiting message,
// which is what names the image that will not pull.
//
// The observation and the intake decision are separate strings on purpose.
// WorkersNotStarting reports this fact on every set and decides nothing, so its message
// must not say intake is gated — on the default ungated set it is not.
func notStartingObservation(pods []notStartingPod) string {
	parts := make([]string, 0, len(pods))
	for _, p := range pods {
		parts = append(parts, fmt.Sprintf("%s (%s)", p.name, p.detail))
	}
	return fmt.Sprintf("%d worker pod(s) were placed on a node but could not be started: %s",
		len(pods), strings.Join(parts, "; "))
}

// notStartingMessage is the gated form: the same observation, prefixed with the
// consequence only a set with a capacity gate has.
func notStartingMessage(pods []notStartingPod) string {
	return "job intake is gated: " + notStartingObservation(pods)
}

// gatewayNodeAutoscaling returns the gateway's effective node-autoscaling fact,
// applying the Present default for an unset spec.clusterCapacity (an older object
// stored before the field existed, or a gateway the AGC could not resolve).
//
// Present is the fail-safe direction rather than the common one: under it the gate
// refuses intake only on an explicit autoscaler declination, so a missing or wrong
// value can only under-gate — which is today's behavior — whereas defaulting to
// Absent would gate on the scheduler's verdict alone and refuse jobs on any elastic
// cluster that had not set the field.
func gatewayNodeAutoscaling(gw *v2.ActionsGateway) string {
	if gw == nil || gw.Spec.ClusterCapacity == nil || gw.Spec.ClusterCapacity.NodeAutoscaling == "" {
		return v2.NodeAutoscalingPresent
	}
	return gw.Spec.ClusterCapacity.NodeAutoscaling
}

// autoscalerVerdictRecheck is how often a gated set on an elastic cluster re-reads its
// stuck pods' Events while any pod is stuck.
//
// A periodic re-check is required rather than merely nice: the signal lives in Event
// objects, which nothing in the AGC watches (a cluster-wide Event informer is the load
// problem this mode is designed around), so neither the autoscaler's declination
// arriving nor its later scale-up would otherwise re-trigger a reconcile. Both
// directions matter — without it the gate would close late, and, worse, would stay
// closed after the autoscaler started acting.
const autoscalerVerdictRecheck = 30 * time.Second

// maxAutoscalerVerdictPodReads bounds the uncached Event reads one reconcile may spend.
// One recognized declination is enough to close the gate, and the pods are sorted
// oldest-first, so a set with a hundred stuck pods pays the same bounded cost as one
// with eight and still reads the pods most likely to carry a settled verdict. The
// truncation can only under-gate, which is the safe direction.
const maxAutoscalerVerdictPodReads = 8

// evalAutoscalerVerdictGate is the elastic-cluster path: it gates only when the
// autoscaler has recorded, against one of this set's stuck worker pods, that it will
// not add a node for it. Events are read only for pods the WorkersUnschedulable
// evaluation found stuck past the scheduling grace, and for at most
// maxAutoscalerVerdictPodReads of them, so a healthy set costs no reads. It fails
// open at every step: no stuck pods, no wired Event reader, an unreadable Event list,
// and an unrecognized vocabulary all leave intake as it is. A read error does not
// abort the scan, since a later pod may still carry a declination, but it is
// reported in the message when nothing gated.
func (r *RunnerSetReconciler) evalAutoscalerVerdictGate(ctx context.Context, unsched workersUnschedulable) (bool, string, string, time.Duration) {
	if len(unsched.stuckPods) == 0 {
		return false, v2.ReasonCapacityAvailable,
			"no worker pod is waiting on the cluster autoscaler; job intake is not gated", 0
	}
	if r.EventReader == nil {
		return false, v2.ReasonCapacityAvailable,
			"cannot read worker pod Events (no direct API reader is wired); job intake is not gated",
			autoscalerVerdictRecheck
	}

	pods := unsched.stuckPods
	truncated := 0
	if len(pods) > maxAutoscalerVerdictPodReads {
		truncated = len(pods) - maxAutoscalerVerdictPodReads
		pods = pods[:maxAutoscalerVerdictPodReads]
	}

	var readErr error
	for _, pod := range pods {
		evts, err := r.podEvents(ctx, pod)
		if err != nil {
			if readErr == nil {
				readErr = err
			}
			continue
		}
		if declined, detail := autoscalerDeclination(pod, evts); declined {
			return true, v2.ReasonScaleUpDeclined, fmt.Sprintf(
				"job intake is gated: the cluster autoscaler declined to add a node for worker pod %s: %s",
				pod.Name, detail), autoscalerVerdictRecheck
		}
	}

	if readErr != nil {
		return false, v2.ReasonCapacityAvailable, fmt.Sprintf(
			"could not read worker pod Events (%v); job intake is not gated", readErr), autoscalerVerdictRecheck
	}
	msg := fmt.Sprintf("%d worker pod(s) are unschedulable, but no cluster autoscaler has declined to add a node "+
		"for them; job intake is not gated", len(unsched.stuckPods))
	if truncated > 0 {
		msg += fmt.Sprintf(" (Events checked for the %d oldest; %d not checked this pass)", len(pods), truncated)
	}
	return false, v2.ReasonCapacityAvailable, msg, autoscalerVerdictRecheck
}

// podEvents lists the Events recorded against one pod, field-selected server-side to
// that pod alone and read through the UNCACHED EventReader.
//
// Uncached is the point: the alternative is an Event informer, and Events are the
// highest-churn object in a busy cluster, so caching them would trade a bounded
// per-stuck-pod read for an unbounded steady-state memory and watch cost on every AGC
// — including the vast majority that never enable this mode. The UID is part of the
// selector so a recycled pod name cannot inherit a previous pod's verdict.
func (r *RunnerSetReconciler) podEvents(ctx context.Context, pod *corev1.Pod) ([]corev1.Event, error) {
	var list corev1.EventList
	if err := r.EventReader.List(ctx, &list,
		client.InNamespace(pod.Namespace),
		client.MatchingFields{
			"involvedObject.name": pod.Name,
			"involvedObject.uid":  string(pod.UID),
		},
	); err != nil {
		return nil, err
	}
	return list.Items, nil
}

// clearWorkerCapacityConditions resets the worker-capacity conditions to their benign
// (False) state. Called when references do not resolve: no listeners run and no new
// worker pods are provisioned, so a previously-True capacity condition must not linger
// as a stale alarm behind the dominant Ready=False/<Ref>NotFound signal. Mirrors
// setReapBlockingSidecarStatus(nil)'s clear-on-unresolved behavior.
func (r *RunnerSetReconciler) clearWorkerCapacityConditions(rs *v2.RunnerSet) {
	const unresolvedMsg = "references unresolved; no worker pods are provisioned"
	for _, c := range []struct {
		condType string
		reason   string
	}{
		{v2.ConditionWorkerQuotaPressure, "QuotaHeadroomSufficient"},
		{v2.ConditionWorkerQuotaExceeded, "NoRejection"},
		{v2.ConditionWorkersUnschedulable, v2.ReasonWorkersSchedulable},
		{v2.ConditionWorkersNotStarting, v2.ReasonWorkersStarting},
	} {
		meta.SetStatusCondition(&rs.Status.Conditions, metav1.Condition{
			Type:               c.condType,
			Status:             metav1.ConditionFalse,
			Reason:             c.reason,
			Message:            unresolvedMsg,
			ObservedGeneration: rs.Generation,
		})
	}
	// The capacity gate reads a condition, so a stale True would keep intake gated for
	// a set that is provisioning nothing anyway. Remove it rather than set it False,
	// matching applyCapacityGateCondition's contract that the condition is present only
	// while a gate is actually being evaluated.
	meta.RemoveStatusCondition(&rs.Status.Conditions, v2.ConditionWorkerCapacityDeclined)
}

// evalRunnerSetWorkerQuota computes the worker namespace-quota conditions for a
// RunnerSet: the footprint comes from the resolved RunnerTemplate's PodTemplate (the
// v2 source of the v1 spec.podTemplate) with the sizing profile applied, and the
// ceiling from the set's priorityTiers/maxWorkers. See evalWorkerQuotaFor.
func (r *RunnerSetReconciler) evalRunnerSetWorkerQuota(ctx context.Context, rs *v2.RunnerSet, tmpl *v2.RunnerTemplateSpec) workerQuotaConditions {
	ceiling, bounded := provisioner.WorkerCeilingFromTiers(runnerSetTierThresholds(rs.Spec.PriorityTiers), rs.Spec.MaxWorkers)
	return evalWorkerQuotaFor(ctx, r.Client, workerQuotaPool{
		namespace: rs.Namespace,
		podSpec:   runnerSetWorkerPodSpec(rs, tmpl),
		ceiling:   ceiling,
		bounded:   bounded,
		label:     provisioner.LabelRunnerSet,
		name:      rs.Name,
	})
}

// runnerSetWorkerPodSpec returns the pod spec of the worker this set would provision
// right now: the resolved template's pod spec with the sizing profile applied, as
// runnerSetTarget.Resolve builds it. The WorkerQuota conditions and the admission
// gate's quota rung share it so both size a worker identically. A nil template
// (references unresolved) yields nil.
//
// The whole spec, not just its containers: a worker's quota charge includes its
// native sidecars and its RuntimeClass overhead.
func runnerSetWorkerPodSpec(rs *v2.RunnerSet, tmpl *v2.RunnerTemplateSpec) *corev1.PodSpec {
	if tmpl == nil {
		return nil
	}
	sized := applySizingProfile(tmpl.PodTemplate, rs.Spec.Sizing, tmpl, rs.Status.SizingRecommendation)
	return &sized.Spec
}

// quotaToRunnerSets maps a ResourceQuota event to every RunnerSet in the same
// namespace, so an admin changing the namespace quota refreshes the WorkerQuota
// conditions promptly — mirrors the v1 quotaToRunnerGroups. The cache
// list is already gatewayRef-scoped on a GMC-provisioned AGC, and the Reconcile
// scoping guard drops any foreign set as defense-in-depth.
func (r *RunnerSetReconciler) quotaToRunnerSets(ctx context.Context, obj client.Object) []ctrl.Request {
	return r.runnerSetsMatching(ctx, obj.GetNamespace(), func(*v2.RunnerSet) bool { return true })
}

// evalRunnerSetWorkersUnschedulable computes the WorkersUnschedulable condition for a
// RunnerSet, mirroring RunnerGroupReconciler.evalWorkersUnschedulable: True when at
// least one worker pod has sat Pending past the scheduling grace because the scheduler
// could not place it (PodScheduled=False/Unschedulable). A list failure yields a
// schedulable (False) result — the absence of evidence is not an alarm and the next
// reconcile retries.
func (r *RunnerSetReconciler) evalRunnerSetWorkersUnschedulable(ctx context.Context, rs *v2.RunnerSet) workersUnschedulable {
	var pods corev1.PodList
	if err := r.List(ctx, &pods,
		client.InNamespace(rs.Namespace),
		client.MatchingLabels{provisioner.LabelRunnerSet: rs.Name},
	); err != nil {
		return workersUnschedulable{
			reason:  v2.ReasonWorkersSchedulable,
			message: fmt.Sprintf("could not list worker pods: %v", err),
		}
	}
	return evalWorkersUnschedulableForPods(pods.Items, r.nowFunc()(), runnerSetUnschedulableGrace(rs),
		v2.ReasonWorkersSchedulable, v2.ReasonPodsUnschedulable)
}

// runnerSetUnschedulableGrace is how long a worker pod must sit Pending+Unschedulable
// before WorkersUnschedulable trips. It is half the set's pendingPodDeadline so the
// condition latches and stays stable for a window before the reaper deletes the pod at
// the full deadline: were the grace equal to the deadline, the condition would be
// set in the same pass the pod is reaped and clear on the next reconcile — flapping.
// The factor of one-half gives the operator a visible early-warning window while the
// unschedulable pod still exists.
func runnerSetUnschedulableGrace(rs *v2.RunnerSet) time.Duration {
	d := provisioner.PendingPodDeadlineOrDefault(rs.Spec.PendingPodDeadline) / 2
	if d <= 0 {
		d = time.Second
	}
	return d
}
