package provisioner

import (
	"context"
	"fmt"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Namespace-ResourceQuota headroom arithmetic, shared by the pre-acquisition admission
// gate and the advisory WorkerQuota{Pressure,Exceeded} conditions the reconcilers
// publish, which must agree on it. It lives in the provisioner package because the gate
// does, and the controller package already imports provisioner.
//
// Every consumer sizes a worker from a whole *corev1.PodSpec, resolved through
// ResolveWorkerPodSpec, and never from spec.containers alone: native sidecars and
// RuntimeClass overhead are both quota-charged and both invisible in the container
// list, and a generic ephemeral volume is charged as a PVC that lives in
// spec.volumes, not in any container. The footprint so spans two quota evaluators,
// the pod evaluator (pod_effective_resources.go) and the PVC evaluator
// (pod_storage_claims.go). QuotaHeadroomPods and WorkerQuotaCapacity are the scale-set
// tier's integer form of the same question, so they must read the identical footprint.

// quotaCheck maps a worker-footprint resource to the ResourceQuota hard key that
// constrains it (including the legacy cpu/memory/ephemeral-storage aliases for
// requests).
type quotaCheck struct {
	footprint corev1.ResourceName
	hardKey   corev1.ResourceName
}

// workerQuotaChecks is every fixed-name quota key a worker can be charged against.
// The class-scoped storage keys are NOT here — they are named after the tenant's
// StorageClass, so quotaChecksFor derives them from the footprint instead.
var workerQuotaChecks = []quotaCheck{
	{corev1.ResourcePods, corev1.ResourcePods},
	{corev1.ResourceRequestsCPU, corev1.ResourceRequestsCPU},
	{corev1.ResourceRequestsCPU, corev1.ResourceCPU},
	{corev1.ResourceRequestsMemory, corev1.ResourceRequestsMemory},
	{corev1.ResourceRequestsMemory, corev1.ResourceMemory},
	{corev1.ResourceLimitsCPU, corev1.ResourceLimitsCPU},
	{corev1.ResourceLimitsMemory, corev1.ResourceLimitsMemory},
	// Local ephemeral storage: charged by the pod evaluator exactly like cpu and
	// memory, legacy unprefixed alias included.
	{corev1.ResourceRequestsEphemeralStorage, corev1.ResourceRequestsEphemeralStorage},
	{corev1.ResourceRequestsEphemeralStorage, corev1.ResourceEphemeralStorage},
	{corev1.ResourceLimitsEphemeralStorage, corev1.ResourceLimitsEphemeralStorage},
	// Generic ephemeral volumes: charged by the PVC evaluator against separate
	// objects the pod's admission never touches. See pod_storage_claims.go.
	{corev1.ResourcePersistentVolumeClaims, corev1.ResourcePersistentVolumeClaims},
	{corev1.ResourceRequestsStorage, corev1.ResourceRequestsStorage},
}

// quotaChecksFor returns the checks to run against `demand`: the fixed table above,
// plus an identity check for every class-scoped storage key the footprint carries
// (`<class>.storageclass.storage.k8s.io/...`). Those keys cannot be tabulated ahead
// of time, and skipping them would leave a tenant capped per-StorageClass — the
// usual way a platform caps expensive storage — invisible to the gate.
//
// The derived checks are sorted so a multi-class pod always reports its violations
// in the same order; map order alone would churn the condition message between
// reconciles for no reason.
func quotaChecksFor(demand corev1.ResourceList) []quotaCheck {
	var scoped []corev1.ResourceName
	for name := range demand {
		if isStorageClassQuotaKey(name) {
			scoped = append(scoped, name)
		}
	}
	if len(scoped) == 0 {
		return workerQuotaChecks
	}
	sort.Slice(scoped, func(i, j int) bool { return scoped[i] < scoped[j] })

	checks := make([]quotaCheck, len(workerQuotaChecks), len(workerQuotaChecks)+len(scoped))
	copy(checks, workerQuotaChecks)
	for _, name := range scoped {
		checks = append(checks, quotaCheck{name, name})
	}
	return checks
}

// WorkerFootprint returns the quota footprint of `count` worker pods built from
// the given pod spec: the pod's effective per-pod requests/limits scaled by count,
// plus the pod count. Keys mirror ResourceQuota hard keys. Linear in count.
//
// It takes the whole PodSpec, not just the containers, for the reasons in this file's
// header. Pass a spec that has been through ResolveWorkerPodSpec so .Overhead is
// populated.
//
// Zero-valued keys are omitted rather than emitted as 0, so a shape that declares
// no ephemeral storage and no ephemeral volumes is charged nothing on those keys —
// including against a quota already over its ceiling on them.
func WorkerFootprint(spec *corev1.PodSpec, count int32) corev1.ResourceList {
	if count < 0 {
		count = 0
	}
	out := corev1.ResourceList{
		corev1.ResourcePods: *resource.NewQuantity(int64(count), resource.DecimalSI),
	}
	if spec == nil {
		return out
	}
	reqs := podEffectiveRequests(spec)
	limits := podEffectiveLimits(spec)
	add := func(key corev1.ResourceName, per resource.Quantity) {
		if per.IsZero() {
			return
		}
		out[key] = mulQuantity(per, int64(count))
	}
	add(corev1.ResourceRequestsCPU, reqs[corev1.ResourceCPU])
	add(corev1.ResourceRequestsMemory, reqs[corev1.ResourceMemory])
	add(corev1.ResourceRequestsEphemeralStorage, reqs[corev1.ResourceEphemeralStorage])
	add(corev1.ResourceLimitsCPU, limits[corev1.ResourceCPU])
	add(corev1.ResourceLimitsMemory, limits[corev1.ResourceMemory])
	add(corev1.ResourceLimitsEphemeralStorage, limits[corev1.ResourceEphemeralStorage])

	// The PVCs the pod's generic ephemeral volumes will cause to be created. Scaled
	// by the same count as everything else — n workers create n copies of the pod's
	// claims — but derived by COUNTING volumes rather than summing a declared ask.
	for name, per := range podClaimFootprint(spec) {
		add(name, per)
	}
	return out
}

// mulQuantity returns q multiplied by n via repeated addition (n is bounded by
// the worker ceiling). resource.Quantity has no scalar-multiply primitive that
// preserves the canonical form across DecimalSI and BinarySI.
func mulQuantity(q resource.Quantity, n int64) resource.Quantity {
	out := resource.Quantity{Format: q.Format}
	for i := int64(0); i < n; i++ {
		out.Add(q)
	}
	return out
}

// QuotaHeadroomViolations reports whether `demand` exceeds the remaining headroom
// (hard − used) of any quota for any mapped resource, with a human-readable
// message. Mirrors the GMC proxy headroom check; the logic is intentionally
// duplicated there because the two controllers live in separate Go modules and the
// shared convention (not shared code) keeps them consistent.
//
// Quota scopes are ignored: face-value hard/used is a conservative approximation,
// and both callers treat a miss as fail-open (see WorkerQuotaExhausted).
func QuotaHeadroomViolations(demand corev1.ResourceList, quotas []corev1.ResourceQuota, msgPrefix string) (bool, string) {
	var violations []string
	checks := quotaChecksFor(demand)
	for i := range quotas {
		q := &quotas[i]
		hard := q.Status.Hard
		if len(hard) == 0 {
			hard = q.Spec.Hard
		}
		for _, c := range checks {
			need, ok := demand[c.footprint]
			if !ok {
				continue
			}
			limit, ok := hard[c.hardKey]
			if !ok {
				continue
			}
			remaining := limit.DeepCopy()
			if u, ok := q.Status.Used[c.hardKey]; ok {
				remaining.Sub(u)
			}
			if need.Cmp(remaining) > 0 {
				violations = append(violations, fmt.Sprintf(
					"needs %s more %s but quota %q has %s free", need.String(), c.hardKey, q.Name, remaining.String()))
			}
		}
	}
	if len(violations) == 0 {
		return false, ""
	}
	return true, msgPrefix + strings.Join(violations, "; ")
}

// QuotaHeadroomPods returns how many additional worker pods of the given shape the
// quotas can admit right now: the largest n in [0, max] whose WorkerFootprint clears
// QuotaHeadroomViolations. It is the *integer* form of the same question
// WorkerQuotaExhausted answers as a boolean, for the scale-set tier, which advertises a
// number of jobs per poll.
//
// It is deliberately a search over the shared arithmetic rather than a division: the
// footprint spans several resources with different units and quantity formats, so
// reusing WorkerFootprint/QuotaHeadroomViolations is what guarantees the two tiers can
// never disagree about what fits. The predicate is monotone (the footprint is linear in
// n), which makes the binary search exact in ⌈log2(max+1)⌉ evaluations.
//
// Returns 0 when not even one more pod fits, including when a quota is already
// over-used. It reports nothing about read failures: a caller that cannot list quotas
// must fail open before calling (see WorkerQuotaCapacity).
func QuotaHeadroomPods(spec *corev1.PodSpec, quotas []corev1.ResourceQuota, max int32) int32 {
	if max <= 0 {
		return 0
	}
	fits := func(n int32) bool {
		over, _ := QuotaHeadroomViolations(WorkerFootprint(spec, n), quotas, "")
		return !over
	}
	lo, hi := int32(0), max
	for lo < hi {
		mid := lo + (hi-lo+1)/2
		if fits(mid) {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return lo
}

// WorkerQuotaCapacity returns the total number of worker pods one owner may have in
// flight given live namespace-ResourceQuota headroom — its own non-terminal worker
// pods plus room for more — never reporting above max. It is the scale-set tier's
// expression of the admission gate's quota rung.
//
// active is the owner's own worker pods that already count against the quota's `used`,
// so adding it back converts "how many more fit" into "how many may exist at once". The
// owner's pod count, not the number of jobs GitHub has assigned, biases the answer LOW,
// which is the safe direction (docs/design/04-operational-flows.md, "The ladder as an
// integer").
//
// Deliberately FAIL-OPEN like WorkerQuotaExhausted: a namespace with no quota, or one
// whose quotas cannot be listed, yields bounded=false so the caller keeps its declared
// ceiling. The signal is not authoritative — `.status.used` is eventually consistent
// and quota scopes are ignored — and it can only ever lower the advertised number.
func WorkerQuotaCapacity(ctx context.Context, c client.Reader, ns string, spec *corev1.PodSpec, active, max int32) (limit int32, bounded bool) {
	var quotas corev1.ResourceQuotaList
	if err := c.List(ctx, &quotas, client.InNamespace(ns)); err != nil {
		return 0, false
	}
	if len(quotas.Items) == 0 {
		return 0, false
	}
	if active < 0 {
		active = 0
	}
	headroom := QuotaHeadroomPods(ResolveWorkerPodSpec(ctx, c, spec), quotas.Items, max-active)
	return active + headroom, true
}

// WorkerQuotaExhausted reports whether the namespace ResourceQuotas in ns
// currently lack the headroom to admit one more worker pod of the given shape,
// plus a human-readable detail naming the binding resource.
//
// It is the live read behind the admission gate's quota rung. Deliberately
// FAIL-OPEN: a quota it cannot list, or a namespace with no quota at all, yields
// (false, "") and the provisioner's maxQuotaRetries loop remains the backstop. The
// read is cache-backed (both reconcilers already watch ResourceQuota), so it is cheap
// enough to run once per delivered job, and fresher than the WorkerQuotaExceeded
// condition it mirrors.
//
// The signal is not authoritative: `.status.used` is eventually consistent, a sibling
// AGC can consume the headroom between this read and pod creation, and quota scopes are
// ignored. What gating on it buys: docs/design/04-operational-flows.md, section 4.2
// step 2a.
func WorkerQuotaExhausted(ctx context.Context, c client.Reader, ns string, spec *corev1.PodSpec) (exhausted bool, detail string) {
	var quotas corev1.ResourceQuotaList
	if err := c.List(ctx, &quotas, client.InNamespace(ns)); err != nil {
		return false, ""
	}
	if len(quotas.Items) == 0 {
		return false, ""
	}
	return QuotaHeadroomViolations(WorkerFootprint(ResolveWorkerPodSpec(ctx, c, spec), 1), quotas.Items,
		"namespace ResourceQuota cannot admit another worker pod: ")
}
