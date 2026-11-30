package provisioner

import (
	corev1 "k8s.io/api/core/v1"
)

// Preemption recovery: the discriminator that lets a worker displaced by a
// higher priorityTiers tier reach the same automatic re-run a kubelet eviction does.
// kube-scheduler preemption DELETES its victim after stamping a DisruptionTarget
// condition, and never produces the PodFailed/Evicted shape. Two constraints:
//
//   - Detection must key on the CONDITION, never the phase. A preempted worker lands in
//     Pending, Succeeded or Failed depending on what its container was doing, so no
//     phase/reason pair separates a disruption from an ordinary outcome.
//   - It must match the full type/status/REASON triple, never the condition type alone.
//     The eviction API stamps the same type with its own reason, so a type-only match
//     would silently pull in the drain path, which is gated separately — on the deletion
//     mark, not on this condition (see deletion.go).
//
// Design: docs/design/04-operational-flows.md ("Which disruptions are recovered", "Why
// preemption deletes rather than evicts"); the operator-facing half is
// docs/operations/troubleshooting.md.

// PreemptedByScheduler reports whether pod was removed by kube-scheduler preemption.
//
// The full triple is required — type DisruptionTarget, status True, reason
// PreemptionByScheduler — rather than the reason alone. DisruptionTarget is the shared
// condition for every disruption cause (the kubelet's own TerminationByKubelet, the
// eviction API, garbage collection), so the reason is what narrows it to preemption, and
// the status is what keeps a stale False condition from being read as a live one.
//
// It is exported for the owning reconcilers' worker-pod watch predicate, which must
// admit the update that adds this condition: a preemption changes no phase, so without
// that edge the recovery scan below is never woken while the victim still exists.
func PreemptedByScheduler(pod *corev1.Pod) bool {
	for i := range pod.Status.Conditions {
		c := &pod.Status.Conditions[i]
		if c.Type == corev1.DisruptionTarget &&
			c.Status == corev1.ConditionTrue &&
			c.Reason == corev1.PodReasonPreemptionByScheduler {
			return true
		}
	}
	return false
}

// Recovery causes, carried into the log line, the Kubernetes Event, and the `cause`
// label on the eviction counters. The retry budget is deliberately NOT split by cause:
// maxEvictionRetries stays a hard lifetime cap per run_id across all causes together.
// The label exists because the operator response differs per cause
// (docs/operations/troubleshooting.md, "Evicted Worker Pods Exhausting Retry Budget").
//
// recoveryCauseAbandoned is the one whose re-run is not immediate: the run was
// force-cancelled and the re-run waits for capacity to return (abandoned_rerun.go).
// recoveryCauseVanished is named for what was observed rather than for what happened:
// the worker was gone when the AGC came back (orphaned_scaleset.go). recoveryCauseOOM
// is a retry class's rather than a disruption arm's (oom_class.go).
const (
	recoveryCauseEviction     = "eviction"
	recoveryCausePreemption   = "preemption"
	recoveryCauseDeletion     = "deletion"
	recoveryCauseNodeShutdown = "node_shutdown"
	recoveryCauseAbandoned    = "abandoned"
	recoveryCauseVanished     = "vanished"
	recoveryCauseOOM          = "oom"
)
