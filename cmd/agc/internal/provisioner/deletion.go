package provisioner

import (
	"time"

	corev1 "k8s.io/api/core/v1"
)

// Drained-worker recovery: the discriminator that lets a worker taken away by a
// `kubectl drain` or a bare `kubectl delete pod` reach the same automatic re-run an
// eviction or a preemption does. It is metadata.deletionTimestamp being set at the
// moment the terminal phase publishes; neither phase nor reason can carry it. The
// design boundary is the table in docs/design/04-operational-flows.md, "Which
// disruptions are recovered".
//
// The one deleter that must NOT trigger recovery is the AGC itself. Every AGC-issued
// delete of a worker that has not already reached its terminal phase is therefore
// preceded by an AnnotationDeletionReason stamp, and both tiers' detection treats a
// stamped pod's deletion as the AGC's own.
//
// A deletion path added later owes that exclusion, and owes the specs too: a spec such
// as E2E_GitHub_CancelledRunLeavesNoDeletionMark skips without live-GitHub credentials,
// so a new deleter can invalidate it with no gate going red. deletion_inventory_test.go
// is the tripwire: it fails on any added, moved or renamed client delete in this module
// and prints the full spec roster, marking the ones no gate can run.

// AnnotationDeletionReason is stamped on a worker pod, with the deletion reason as its
// value, immediately before the AGC deletes that pod itself. Its presence is how both
// tiers' graceful-deletion recovery tells the AGC's own cleanup from an external
// drain or delete — without it, every reaper delete would look like a disruption and
// re-run a job the AGC deliberately gave up on.
//
// It is controller-set and informational: never set it by hand (a hand-set stamp
// suppresses automatic recovery for that pod) and never use it for security enforcement.
const AnnotationDeletionReason = "actions-gateway.com/deletion-reason"

// deletedByAGC reports whether the AGC marked pod's deletion as its own before
// issuing it (AnnotationDeletionReason).
func deletedByAGC(pod *corev1.Pod) bool {
	_, ok := pod.Annotations[AnnotationDeletionReason]
	return ok
}

// externallyDeletedBeforeTerminal reports whether pod was externally deleted before it
// reached its terminal phase: the predicate both tiers' detection shares.
//
// The mark alone is not enough, so the delete is ordered against the container's
// termination record. That excludes a later cleanup of an already-failed pod, and a
// deleted worker whose container never started (podEverStarted has the shape).
//
// The ordering uses the deletion REQUEST time, not deletionTimestamp itself, which the
// apiserver stamps as request time PLUS the grace period: comparing the raw mark
// recovers only a worker that ignored SIGTERM to its SIGKILL. E2E_AGC_ScaleSetRecovery
// catches that on a real kubelet; envtest never sees the offset because its unscheduled
// pods delete with grace collapsed to zero. Design:
// docs/design/04-operational-flows.md, "Detecting a disruption is not the same as
// claiming it".
func externallyDeletedBeforeTerminal(pod *corev1.Pod) bool {
	if pod.DeletionTimestamp.IsZero() || deletedByAGC(pod) {
		return false
	}
	terminal := podTerminationRecordTime(pod)
	if terminal.IsZero() {
		return false // no container ever terminated: nothing reportable to re-run
	}
	return !deletionRequestedAt(pod).After(terminal)
}

// deletionRequestedAt returns when pod's deletion was requested: deletionTimestamp
// minus the grace period the apiserver folded into it (the two fields are stamped
// together, and re-stamped together when a shorter-grace delete supersedes). Call only
// with a non-zero DeletionTimestamp.
func deletionRequestedAt(pod *corev1.Pod) time.Time {
	t := pod.DeletionTimestamp.Time
	if pod.DeletionGracePeriodSeconds != nil {
		t = t.Add(-time.Duration(*pod.DeletionGracePeriodSeconds) * time.Second)
	}
	return t
}

// podTerminationRecordTime returns the latest container terminated.finishedAt the
// kubelet recorded, or the zero time when no container ever terminated.
func podTerminationRecordTime(pod *corev1.Pod) time.Time {
	var t time.Time
	for i := range pod.Status.ContainerStatuses {
		if term := pod.Status.ContainerStatuses[i].State.Terminated; term != nil && term.FinishedAt.Time.After(t) {
			t = term.FinishedAt.Time
		}
	}
	return t
}

// PodTerminalTime returns when pod reached its terminal phase: the latest container
// terminated.finishedAt (set by the kubelet). Pods with no termination record (e.g.
// Unknown after node loss) fall back to the creation timestamp, which overstates the
// age — the conservative direction for its reaper caller (it reaps sooner).
func PodTerminalTime(pod *corev1.Pod) time.Time {
	if t := podTerminationRecordTime(pod); !t.IsZero() {
		return t
	}
	return pod.CreationTimestamp.Time
}
