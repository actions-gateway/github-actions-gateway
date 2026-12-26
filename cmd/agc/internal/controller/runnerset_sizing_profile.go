package controller

import (
	"math/bits"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/actions-gateway/github-actions-gateway/agc/internal/provisioner"
	"github.com/actions-gateway/github-actions-gateway/agc/internal/usage"
	"github.com/actions-gateway/github-actions-gateway/api/v2"
)

// defaultThroughputHeadroomPercent is the Throughput profile's memory-limit
// headroom over the observed per-job peak when LimitHeadroomPercent is unset.
const defaultThroughputHeadroomPercent = 150

// Sizing-profile actuation. applySizingProfile runs from runnerSetTarget.Resolve on
// every acquired job, reading status.sizingRecommendation, so a spec edit takes
// effect on the next job without a restart. It writes only the cpu/memory keys, so
// extended resources (GPUs) pass through byte-identical. Binpack/Throughput apply
// only when every template container has a confident recommendation
// (usage.MinSamplesForDrift); otherwise the pod keeps the template's static values,
// since predictable QoS beats partial actuation. The template is deep-copied before
// mutating, so the informer-cached RunnerTemplate is never written through.

// sizingProfileApplies reports whether the configured profile would actuate
// given the persisted recommendation — the single predicate shared by the
// pod-build transform and the status.sizingProfileState reporting, so the two
// can never disagree.
func sizingProfileApplies(sizing *v2.WorkerSizing, template *v2.RunnerTemplateSpec, recs []v2.ContainerSizingRecommendation) bool {
	if sizing == nil || template == nil {
		return false
	}
	switch sizing.Profile {
	case v2.SizingProfileNodeShare:
		return sizing.NodeShare != nil
	case v2.SizingProfileBinpack, v2.SizingProfileThroughput:
		for i := range template.PodTemplate.Spec.Containers {
			if rec := recommendationFor(recs, template.PodTemplate.Spec.Containers[i].Name); rec == nil ||
				rec.SampleCount < usage.MinSamplesForDrift {
				return false
			}
		}
		return len(template.PodTemplate.Spec.Containers) > 0
	default:
		return false
	}
}

// applySizingProfile returns the pod template to provision with: the input
// template untouched when the profile does not actuate, or a deep-copied
// template with the derived cpu/memory values applied.
func applySizingProfile(template corev1.PodTemplateSpec, sizing *v2.WorkerSizing, tmplSpec *v2.RunnerTemplateSpec, recs []v2.ContainerSizingRecommendation) corev1.PodTemplateSpec {
	if !sizingProfileApplies(sizing, tmplSpec, recs) {
		return template
	}
	out := template.DeepCopy()
	// Mark the pod as profile-derived. Only pods carrying this were built
	// from the derived values, which is what lets the SizingProfileOverridden check
	// tell an admission-injected CPU limit from a template one — and it answers the
	// same question for a human reading the pod.
	if out.Annotations == nil {
		out.Annotations = map[string]string{}
	}
	out.Annotations[provisioner.AnnotationSizingProfile] = sizing.Profile
	switch sizing.Profile {
	case v2.SizingProfileNodeShare:
		applyNodeShare(&out.Spec, sizing)
	case v2.SizingProfileBinpack:
		for i := range out.Spec.Containers {
			c := &out.Spec.Containers[i]
			rec := recommendationFor(recs, c.Name)
			// Binpack: requests == limits from the history → Guaranteed QoS.
			cpu := capAtPodLimit(clampQuantity(rec.Requests[corev1.ResourceCPU], sizing, corev1.ResourceCPU), &out.Spec, corev1.ResourceCPU)
			mem := capAtPodLimit(clampQuantity(rec.Limits[corev1.ResourceMemory], sizing, corev1.ResourceMemory), &out.Spec, corev1.ResourceMemory)
			setResource(&c.Resources, corev1.ResourceCPU, cpu, cpu)
			setResource(&c.Resources, corev1.ResourceMemory, mem, mem)
		}
		// Requests only: a memory limit cut below the observed peak kills the job.
		holdAllRequests(&out.Spec)
	case v2.SizingProfileThroughput:
		headroom := int64(defaultThroughputHeadroomPercent)
		if sizing.LimitHeadroomPercent != nil {
			headroom = int64(*sizing.LimitHeadroomPercent)
		}
		for i := range out.Spec.Containers {
			c := &out.Spec.Containers[i]
			rec := recommendationFor(recs, c.Name)
			// No CPU limit, so jobs burst. The memory limit is clamped like a request
			// because the peak is the job's own: unclamped, it could climb by the
			// headroom factor each generation.
			cpuReq := clampQuantity(rec.Requests[corev1.ResourceCPU], sizing, corev1.ResourceCPU)
			memReq := capAtPodLimit(clampQuantity(rec.Requests[corev1.ResourceMemory], sizing, corev1.ResourceMemory), &out.Spec, corev1.ResourceMemory)
			memPeak := rec.ObservedPeak[corev1.ResourceMemory]
			memLimit := capAtPodLimit(clampQuantity(scaleQuantity(corev1.ResourceMemory, memPeak, headroom), sizing, corev1.ResourceMemory),
				&out.Spec, corev1.ResourceMemory)
			if memLimit.Cmp(memReq) < 0 {
				memLimit = memReq
			}
			setResource(&c.Resources, corev1.ResourceCPU, cpuReq, resource.Quantity{})
			delete(c.Resources.Limits, corev1.ResourceCPU)
			setResource(&c.Resources, corev1.ResourceMemory, memReq, memLimit)
		}
		holdAllRequests(&out.Spec)
	}
	return *out
}

// memoryRetryPolicy is the out-of-memory retry rule of a profile that derives memory
// limits from history: the same headroom over the killed limit that the
// profile puts over an observed peak, capped at maxRequests like the profile's own
// limit, so a retry never buys memory the profile's clamp would refuse. Nil for every
// other profile, whose next pod gets the limit the killed one had.
func memoryRetryPolicy(sizing *v2.WorkerSizing) *provisioner.MemoryRetryPolicy {
	if sizing == nil {
		return nil
	}
	policy := &provisioner.MemoryRetryPolicy{Ceiling: sizing.MaxRequests[corev1.ResourceMemory]}
	switch sizing.Profile {
	case v2.SizingProfileBinpack:
		policy.HeadroomPercent = int64(usage.MemLimitHeadroom * 100)
		policy.RequestsFollow = true
	case v2.SizingProfileThroughput:
		policy.HeadroomPercent = defaultThroughputHeadroomPercent
		if sizing.LimitHeadroomPercent != nil {
			policy.HeadroomPercent = int64(*sizing.LimitHeadroomPercent)
		}
	default:
		return nil
	}
	return policy
}

// applyNodeShare sets the runner container's requests to the declared per-node
// envelope divided by workersPerNode. Only the runner container: sidecars keep
// their template ask, and the operator accounts for them when choosing
// workersPerNode. Limits keep the template's values.
func applyNodeShare(spec *corev1.PodSpec, sizing *v2.WorkerSizing) {
	share := sizing.NodeShare
	for i := range spec.Containers {
		c := &spec.Containers[i]
		if c.Name != provisioner.WorkerContainerName {
			continue
		}
		for _, res := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
			alloc, ok := share.Allocatable[res]
			if !ok {
				continue
			}
			q := divideQuantity(res, alloc, int64(share.WorkersPerNode))
			q = clampQuantity(q, sizing, res)
			if c.Resources.Requests == nil {
				c.Resources.Requests = corev1.ResourceList{}
			}
			c.Resources.Requests[res] = q
			holdRequestsToPodLevel(spec, res, func(name string) bool { return name == provisioner.WorkerContainerName })
			q = c.Resources.Requests[res]
			// A template limit below the derived request would be rejected at
			// admission; lift it to the request rather than provision a pod
			// the apiserver refuses.
			if lim, ok := c.Resources.Limits[res]; ok && lim.Cmp(q) < 0 {
				c.Resources.Limits[res] = q
			}
		}
	}
}

// recommendationFor returns the recommendation entry for a container, or nil.
func recommendationFor(recs []v2.ContainerSizingRecommendation, name string) *v2.ContainerSizingRecommendation {
	for i := range recs {
		if recs[i].Container == name {
			return &recs[i]
		}
	}
	return nil
}

// setResource writes a request (and, when non-zero, a limit) for one resource
// name, preserving every other key in the maps (extended resources pass
// through untouched).
func setResource(res *corev1.ResourceRequirements, name corev1.ResourceName, req, limit resource.Quantity) {
	if res.Requests == nil {
		res.Requests = corev1.ResourceList{}
	}
	res.Requests[name] = req
	if limit.IsZero() {
		return
	}
	if res.Limits == nil {
		res.Limits = corev1.ResourceList{}
	}
	res.Limits[name] = limit
}

// clampQuantity bounds a derived value within the profile's optional
// minRequests/maxRequests clamps.
func clampQuantity(q resource.Quantity, sizing *v2.WorkerSizing, name corev1.ResourceName) resource.Quantity {
	if min, ok := sizing.MinRequests[name]; ok && q.Cmp(min) < 0 {
		return min
	}
	if max, ok := sizing.MaxRequests[name]; ok && q.Cmp(max) > 0 {
		return max
	}
	return q
}

// capAtPodLimit lowers q to spec's pod-level limit for name, where it sets one: the
// API server refuses a container limit above it.
func capAtPodLimit(q resource.Quantity, spec *corev1.PodSpec, name corev1.ResourceName) resource.Quantity {
	if spec.Resources == nil {
		return q
	}
	if lim, ok := spec.Resources.Limits[name]; ok && q.Cmp(lim) > 0 {
		return lim
	}
	return q
}

// holdAllRequests is holdRequestsToPodLevel for a profile that derives the CPU and memory
// request of every container.
func holdAllRequests(spec *corev1.PodSpec) {
	for _, res := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		holdRequestsToPodLevel(spec, res, func(string) bool { return true })
	}
}

// holdRequestsToPodLevel lowers the requests for name of the containers derived names,
// each by the same factor, until together they fit what spec's pod-level resources leave
// them. It overrides minRequests: the API server refuses a pod past that room.
func holdRequestsToPodLevel(spec *corev1.PodSpec, name corev1.ResourceName, derived func(container string) bool) {
	room, ok := provisioner.PodLevelRequestRoom(spec, name, derived)
	if !ok {
		return
	}
	var sum resource.Quantity
	for i := range spec.Containers {
		if derived(spec.Containers[i].Name) {
			sum.Add(spec.Containers[i].Resources.Requests[name])
		}
	}
	if sum.Cmp(room) <= 0 {
		return
	}
	if room.Sign() < 0 {
		room = resource.Quantity{Format: room.Format}
	}
	for i := range spec.Containers {
		if c := &spec.Containers[i]; derived(c.Name) {
			c.Resources.Requests[name] = shareOf(name, c.Resources.Requests[name], room, sum)
		}
	}
}

// shareOf returns room × q ÷ sum, for q <= sum. It rounds down so that the shares never
// add up past room: CPU to the millicore, memory to 1Mi where the share is that large.
func shareOf(name corev1.ResourceName, q, room, sum resource.Quantity) resource.Quantity {
	// 128-bit, because the product of two memory sizes overflows an int64.
	mulDiv := func(a, b, c int64) int64 {
		hi, lo := bits.Mul64(uint64(a), uint64(b))
		quo, _ := bits.Div64(hi, lo, uint64(c))
		return int64(quo)
	}
	if name == corev1.ResourceCPU {
		return *resource.NewMilliQuantity(mulDiv(q.MilliValue(), room.MilliValue(), sum.MilliValue()), resource.DecimalSI)
	}
	share := mulDiv(q.Value(), room.Value(), sum.Value())
	if share >= 1<<20 {
		share = roundDownMi(share)
	}
	return *resource.NewQuantity(share, resource.BinarySI)
}

// scaleQuantity returns q × percent/100. CPU scales in millicores; memory in
// whole bytes rounded down to 1Mi (milli-byte quantities are legal but
// unreadable, and sizing is far coarser than 1Mi anyway).
func scaleQuantity(name corev1.ResourceName, q resource.Quantity, percent int64) resource.Quantity {
	if name == corev1.ResourceCPU {
		return *resource.NewMilliQuantity(q.MilliValue()*percent/100, resource.DecimalSI)
	}
	return *resource.NewQuantity(roundDownMi(q.Value()*percent/100), resource.BinarySI)
}

// divideQuantity returns q ÷ n, with the same unit handling as scaleQuantity.
func divideQuantity(name corev1.ResourceName, q resource.Quantity, n int64) resource.Quantity {
	if name == corev1.ResourceCPU {
		return *resource.NewMilliQuantity(q.MilliValue()/n, resource.DecimalSI)
	}
	return *resource.NewQuantity(roundDownMi(q.Value()/n), resource.BinarySI)
}

// roundDownMi rounds bytes down to a 1Mi boundary (never below 1Mi).
func roundDownMi(bytes int64) int64 {
	const mi = 1 << 20
	if bytes < mi {
		return mi
	}
	return bytes / mi * mi
}
