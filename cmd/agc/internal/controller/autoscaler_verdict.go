package controller

import (
	"time"

	corev1 "k8s.io/api/core/v1"
)

// On a cluster that can grow, the capacity gate reads the cluster autoscaler's own
// declination off a stuck worker pod's Events, not the scheduler's verdict: an
// unschedulable pod there is the request for a node. Design:
// docs/design/appendix-h-v2-api-decomposition.md §H.7, "How the elastic-cluster
// signal is read".
//
// Two event vocabularies are recognized, each emitted from shared core code that
// every cloud provider vendors: cluster-autoscaler's
// processors/status/eventing_scale_up_processor.go and Karpenter's
// pkg/controllers/provisioning/scheduling/events.go. The managed offerings are not a
// third: GKE's autoscaler is CA-derived, EKS runs upstream CA or Karpenter, AKS runs
// CA or Node Auto Provisioning (which is Karpenter), and OpenShift's
// MachineAutoscaler wraps CA.

// Event reasons the two autoscaler projects emit on a pending pod. Each project has
// one declination reason and one acting reason; nothing else is recognized.
const (
	// reasonNotTriggerScaleUp is cluster-autoscaler's declination: "pod didn't trigger
	// scale-up: <per-node-group reasons>", emitted only when a loop concluded WITHOUT
	// attempting a scale-up. Unique to CA — kube-scheduler never emits it — so unlike
	// FailedScheduling it needs no reporter discrimination.
	reasonNotTriggerScaleUp = "NotTriggerScaleUp"
	// reasonTriggeredScaleUp is cluster-autoscaler acting: a node group is growing for
	// this pod, so the pod is a live request and the gate must stay open.
	reasonTriggeredScaleUp = "TriggeredScaleUp"
	// reasonFailedScheduling is Karpenter's declination ("Failed to schedule pod,
	// <err>") AND kube-scheduler's ordinary transient scheduling failure. Only a
	// non-scheduler reporter makes it the former.
	reasonFailedScheduling = "FailedScheduling"
	// reasonNominated is Karpenter acting: it has picked a NodeClaim for this pod.
	reasonNominated = "Nominated"
)

// defaultSchedulerName is kube-scheduler's own name, and the value the API server
// defaults an unset pod.spec.schedulerName to.
const defaultSchedulerName = "default-scheduler"

// autoscalerConcurrencyWindow is how far apart an acting event and a later declination
// must be before the declination supersedes it. Inside the window the pair is one
// autoscaler loop's own output and resolves to not-declined: cluster-autoscaler emits
// both verdicts for one pod milliseconds apart, declination last (measured on v1.36.1).
//
// One second exceeds the spread of one loop's events and stays well below the gap
// between loops (cluster-autoscaler's default --scan-interval is 10s and Karpenter's
// provisioning batch is bounded at 10s), so a declination from a later loop still
// gates. It is also the quantum of the legacy Event recorder both projects record
// through (CA v1.36.1 and Karpenter v1.14.0 set LastTimestamp and leave EventTime
// null), which collapses such a pair into a tie that already resolves open; the
// window keeps a move to a microsecond-resolution recorder from gating a set the
// cluster is growing for. Design: docs/design/appendix-h-v2-api-decomposition.md §H.7.
const autoscalerConcurrencyWindow = time.Second

// autoscalerEventClass is what one Event says about whether a node is coming.
type autoscalerEventClass int

const (
	// classIrrelevant: the event says nothing about autoscaling this pod.
	classIrrelevant autoscalerEventClass = iota
	// classDeclined: an autoscaler recorded that it will not add a node for this pod.
	classDeclined
	// classActing: an autoscaler is adding (or has picked) a node for this pod.
	classActing
)

// autoscalerDeclination reports whether the autoscaler has declined to make room for
// pod, given the Events recorded against it, and returns the autoscaler's own text
// for the condition message.
//
// It declines only when the newest declination post-dates the newest acting event by
// more than autoscalerConcurrencyWindow, so a declination since superseded by a
// scale-up reopens the gate. No relevant events (an unrecognized autoscaler, one that
// has not looked at the pod yet, or none at all) yields false.
func autoscalerDeclination(pod *corev1.Pod, evts []corev1.Event) (declined bool, detail string) {
	schedulerName := pod.Spec.SchedulerName
	if schedulerName == "" {
		schedulerName = defaultSchedulerName
	}

	var declinedAt, actingAt time.Time
	var haveDeclined, haveActing bool
	declinedMsg := ""
	for i := range evts {
		e := &evts[i]
		class := classifyAutoscalerEvent(e, schedulerName)
		if class == classIrrelevant {
			continue
		}
		at := eventTime(e)
		if class == classDeclined {
			if !haveDeclined || at.After(declinedAt) {
				declinedAt, declinedMsg, haveDeclined = at, truncate(e.Message, 200), true
			}
			continue
		}
		if !haveActing || at.After(actingAt) {
			actingAt, haveActing = at, true
		}
	}

	if !haveDeclined {
		return false, ""
	}
	// An acting event supersedes a declination immediately (the fail-open direction);
	// a declination supersedes an acting event only from outside the window.
	if haveActing && !declinedAt.After(actingAt.Add(autoscalerConcurrencyWindow)) {
		return false, ""
	}
	return true, declinedMsg
}

// classifyAutoscalerEvent maps one Event to what it says about a node arriving for the
// pod it was recorded against. schedulerName is the pod's own scheduler, so a cluster
// running a non-default scheduler discriminates against THAT name rather than against
// a hardcoded one.
func classifyAutoscalerEvent(e *corev1.Event, schedulerName string) autoscalerEventClass {
	switch e.Reason {
	case reasonNotTriggerScaleUp:
		return classDeclined
	case reasonTriggeredScaleUp:
		return classActing
	case reasonFailedScheduling:
		// The ambiguous one. kube-scheduler emits this for every ordinary transient
		// placement failure, and reading those as declinations would gate a set the
		// cluster was about to grow for — the exact over-gating this mode exists to
		// avoid. Only a positively non-scheduler reporter makes it Karpenter's.
		if reportedByScheduler(e, schedulerName) {
			return classIrrelevant
		}
		return classDeclined
	case reasonNominated:
		// Karpenter has picked a NodeClaim for this pod. Not reporter-discriminated:
		// treating a stray Nominated as "a node is coming" is the fail-open direction.
		return classActing
	}
	return classIrrelevant
}

// reportedByScheduler reports whether e came from the scheduler rather than from an
// autoscaler, checking both the new-style ReportingController and the legacy
// Source.Component (cluster-autoscaler and Karpenter both still record through the
// legacy recorder, and the API server serves the two representations of one event).
//
// An event with NEITHER field set counts as the scheduler's. That is not a guess about
// its origin: the check exists so that an ambiguous reason is read as a declination
// only when the AGC can positively tell it did not come from the scheduler, and an
// unattributable event cannot clear that bar.
func reportedByScheduler(e *corev1.Event, schedulerName string) bool {
	reporter := e.ReportingController
	if reporter == "" {
		reporter = e.Source.Component
	}
	return reporter == "" || reporter == schedulerName || reporter == defaultSchedulerName
}

// eventTime is the most recent moment an Event is known to have been recorded, taking
// the latest of every timestamp field an Event may carry. The two recorder generations
// populate different ones — the legacy recorder sets FirstTimestamp/LastTimestamp and
// bumps LastTimestamp on each repeat, the new-style recorder sets EventTime — so
// reading only one field would silently order every event from the other generation at
// the zero time.
func eventTime(e *corev1.Event) time.Time {
	latest := e.CreationTimestamp.Time
	for _, t := range []time.Time{e.FirstTimestamp.Time, e.LastTimestamp.Time, e.EventTime.Time} {
		if t.After(latest) {
			latest = t
		}
	}
	return latest
}
