package runnercore

import (
	"context"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The callbacks that connect an acquisition tier to the rest of the AGC. None of
// them names a wire protocol or an API version: the classic listener pool and the
// scale-set listener both report through the same sinks, and the provisioner —
// which owns the capacity gate — serves both.

// ConditionUpdater submits RunnerGroup condition updates to the reconciler.
// Implementations must be non-blocking.
type ConditionUpdater interface {
	SetCondition(namespace, name string, cond metav1.Condition)
}

// EventRecorder records a Kubernetes Event about the owning RunnerGroup/RunnerSet
// (identified by namespace/name). The reconciler drains these and records them on
// the live owner object, so job-lifecycle incidents surface in `kubectl describe`
// and event watchers — complementing the metrics/conditions that already track the
// same state. Like ConditionUpdater, implementations must be non-blocking (drop on
// a full channel) so a listener or provisioner goroutine never blocks on event
// delivery. action and note follow the client-go events API (the "what happened"
// verb and the human-readable message).
type EventRecorder interface {
	Event(namespace, name, eventtype, reason, action, note string)
}

// AdmitOutcome tells the admission gate how an admitted job ended. The gate
// spends two different things — a refundable ceiling reservation and a scale-up
// token — and only the reservation can be freed without knowing which happened,
// so release takes the outcome rather than inferring it.
//
// The zero value is AdmitProvisioned: a caller that does not distinguish gets
// today's no-refund behaviour, which is the safe direction for a knob whose
// purpose is to create pods more slowly.
type AdmitOutcome int

const (
	// AdmitProvisioned means the admitted job reached worker-pod creation, so the
	// scale-up token it took bought a pod and is not owed back.
	AdmitProvisioned AdmitOutcome = iota
	// AdmitAborted means the admitted job returned without any worker pod being
	// created — a failed acquire, or a dedup loser whose planID a sibling had
	// already claimed. The token bought nothing, so it is refunded.
	AdmitAborted
)

// AdmitFunc gates job acquisition on available worker capacity. It is called
// after a job is delivered and before the acquisition tier claims it from GitHub.
// ok=false means no capacity: the caller skips the acquire, leaving the job queued
// at GitHub. ok=true returns release, which the caller invokes exactly once when
// the admitted work ends: with AdmitProvisioned once a worker pod has been asked
// for, AdmitAborted on any earlier return. That is what keeps the gate's in-flight
// count to live jobs and charges its rate bucket once per pod, not per delivery.
//
// reason is set only when ok=false and names the rung that refused (an
// AdmitReason* constant); it is the `reason` label on
// actions_gateway_jobs_admission_rejected_total.
//
// The gate is provisioner.Provisioner.Admit. See
// docs/design/04-operational-flows.md § 4.2, step 2a.
type AdmitFunc func(ctx context.Context) (release func(AdmitOutcome), ok bool, reason string)

// AdmitReason* are the AdmitFunc rejection reasons, used verbatim as the `reason`
// label of actions_gateway_jobs_admission_rejected_total. Each leaves the job queued
// at GitHub; what each asks of an operator: docs/design/04-operational-flows.md
// § 4.2, step 2a.
const (
	AdmitReasonCeiling  = "ceiling"
	AdmitReasonQuota    = "quota"
	AdmitReasonCapacity = "capacity"
	AdmitReasonScaleUp  = "scaleup"
)
