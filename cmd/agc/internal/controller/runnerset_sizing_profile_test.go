package controller

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"

	"github.com/actions-gateway/github-actions-gateway/api/v2"
)

const testGPU = corev1.ResourceName("nvidia.com/gpu")

// profileTemplate returns a template spec with a runner container carrying a
// static ask plus one GPU, and an optional dind sidecar.
func profileTemplate(withSidecar bool) *v2.RunnerTemplateSpec {
	runner := corev1.Container{
		Name: "runner",
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("2"),
				corev1.ResourceMemory: resource.MustParse("4Gi"),
				testGPU:               resource.MustParse("1"),
			},
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("4"),
				corev1.ResourceMemory: resource.MustParse("8Gi"),
				testGPU:               resource.MustParse("1"),
			},
		},
	}
	containers := []corev1.Container{runner}
	if withSidecar {
		containers = append(containers, corev1.Container{Name: "dind"})
	}
	return &v2.RunnerTemplateSpec{
		PodTemplate: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: containers}},
	}
}

func confidentRec(container string) v2.ContainerSizingRecommendation {
	return v2.ContainerSizingRecommendation{
		Container: container,
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("500m"),
			corev1.ResourceMemory: resource.MustParse("1Gi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceMemory: resource.MustParse("2Gi"),
		},
		ObservedPeak: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("800m"),
			corev1.ResourceMemory: resource.MustParse("1536Mi"),
		},
		SampleCount: 25,
	}
}

func TestApplySizingProfileStaticIsUntouched(t *testing.T) {
	tmpl := profileTemplate(false)
	for _, sizing := range []*v2.WorkerSizing{nil, {Profile: v2.SizingProfileStatic}} {
		out := applySizingProfile(tmpl.PodTemplate, sizing, tmpl, []v2.ContainerSizingRecommendation{confidentRec("runner")})
		cpu := out.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU]
		if cpu.String() != "2" {
			t.Fatalf("static profile changed the template: cpu request %s", cpu.String())
		}
	}
}

func TestApplySizingProfileBinpack(t *testing.T) {
	tmpl := profileTemplate(false)
	out := applySizingProfile(tmpl.PodTemplate, &v2.WorkerSizing{Profile: v2.SizingProfileBinpack},
		tmpl, []v2.ContainerSizingRecommendation{confidentRec("runner")})

	res := out.Spec.Containers[0].Resources
	// Guaranteed QoS: requests == limits, from the recommendation (cpu p95,
	// memory recommended limit).
	for _, rl := range []corev1.ResourceList{res.Requests, res.Limits} {
		if q := rl[corev1.ResourceCPU]; q.String() != "500m" {
			t.Fatalf("binpack cpu = %s, want 500m", q.String())
		}
		if q := rl[corev1.ResourceMemory]; q.String() != "2Gi" {
			t.Fatalf("binpack memory = %s, want 2Gi", q.String())
		}
		// GPUs byte-identical to the template in every profile.
		if q := rl[testGPU]; q.String() != "1" {
			t.Fatalf("GPU modified: %s", q.String())
		}
	}
	// The input template must not have been mutated (informer-cached object).
	orig := tmpl.PodTemplate.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU]
	if orig.String() != "2" {
		t.Fatalf("input template mutated: cpu request %s", orig.String())
	}
}

func TestApplySizingProfileBinpackAllOrNothing(t *testing.T) {
	tmpl := profileTemplate(true) // runner + dind, but only runner has history
	sizing := &v2.WorkerSizing{Profile: v2.SizingProfileBinpack}
	recs := []v2.ContainerSizingRecommendation{confidentRec("runner")}

	if sizingProfileApplies(sizing, tmpl, recs) {
		t.Fatal("profile must not apply while a template container lacks a confident recommendation")
	}
	out := applySizingProfile(tmpl.PodTemplate, sizing, tmpl, recs)
	cpu := out.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU]
	if cpu.String() != "2" {
		t.Fatalf("partial history must fall back to the template, got cpu %s", cpu.String())
	}

	// Low-confidence recommendation on the second container: still not applied.
	low := confidentRec("dind")
	low.SampleCount = 5
	if sizingProfileApplies(sizing, tmpl, append(recs, low)) {
		t.Fatal("profile must not apply below the confidence minimum")
	}
	// Confident on both: applies.
	if !sizingProfileApplies(sizing, tmpl, []v2.ContainerSizingRecommendation{confidentRec("runner"), confidentRec("dind")}) {
		t.Fatal("profile should apply once every container is confident")
	}
}

func TestApplySizingProfileThroughput(t *testing.T) {
	tmpl := profileTemplate(false)
	out := applySizingProfile(tmpl.PodTemplate, &v2.WorkerSizing{Profile: v2.SizingProfileThroughput},
		tmpl, []v2.ContainerSizingRecommendation{confidentRec("runner")})

	res := out.Spec.Containers[0].Resources
	if q := res.Requests[corev1.ResourceCPU]; q.String() != "500m" {
		t.Fatalf("throughput cpu request = %s, want 500m", q.String())
	}
	if _, ok := res.Limits[corev1.ResourceCPU]; ok {
		t.Fatal("throughput must remove the CPU limit")
	}
	// Memory limit = observed peak (1536Mi) × default 150% = 2304Mi.
	if q := res.Limits[corev1.ResourceMemory]; q.String() != "2304Mi" {
		t.Fatalf("throughput memory limit = %s, want 2304Mi", q.String())
	}
	if q := res.Limits[testGPU]; q.String() != "1" {
		t.Fatalf("GPU modified: %s", q.String())
	}

	// Custom headroom.
	out = applySizingProfile(tmpl.PodTemplate,
		&v2.WorkerSizing{Profile: v2.SizingProfileThroughput, LimitHeadroomPercent: ptr.To(int32(200))},
		tmpl, []v2.ContainerSizingRecommendation{confidentRec("runner")})
	if q := out.Spec.Containers[0].Resources.Limits[corev1.ResourceMemory]; q.String() != "3Gi" {
		t.Fatalf("throughput 200%% memory limit = %s, want 3Gi", q.String())
	}
}

func TestApplySizingProfileNodeShare(t *testing.T) {
	tmpl := profileTemplate(true)
	sizing := &v2.WorkerSizing{
		Profile: v2.SizingProfileNodeShare,
		NodeShare: &v2.NodeShareSizing{
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("15"),
				corev1.ResourceMemory: resource.MustParse("60Gi"),
			},
			WorkersPerNode: 4,
		},
	}
	// NodeShare needs no history.
	out := applySizingProfile(tmpl.PodTemplate, sizing, tmpl, nil)

	res := out.Spec.Containers[0].Resources
	if q := res.Requests[corev1.ResourceCPU]; q.String() != "3750m" {
		t.Fatalf("nodeshare cpu request = %s, want 3750m (15 / 4)", q.String())
	}
	if q := res.Requests[corev1.ResourceMemory]; q.String() != "15Gi" {
		t.Fatalf("nodeshare memory request = %s, want 15Gi (60Gi / 4)", q.String())
	}
	// Template memory limit (8Gi) below the derived request is lifted to it.
	if q := res.Limits[corev1.ResourceMemory]; q.String() != "15Gi" {
		t.Fatalf("nodeshare memory limit = %s, want lifted to 15Gi", q.String())
	}
	if q := res.Requests[testGPU]; q.String() != "1" {
		t.Fatalf("GPU modified: %s", q.String())
	}
	// The sidecar keeps its (empty) template ask.
	if len(out.Spec.Containers[1].Resources.Requests) != 0 {
		t.Fatalf("sidecar resources modified: %+v", out.Spec.Containers[1].Resources)
	}
}

// A Guaranteed node share is reachable today without a NodeShare-specific QoS
// knob: the limit-lift rule (a template limit below the derived request is
// raised to it, so the apiserver cannot reject the pod) lands requests ==
// limits on the runner container whenever the template's limits sit at or below
// the derived share. The case against adding that knob rests partly on this
// property, so it is pinned rather than left to the reader of applyNodeShare —
// the sibling TestApplySizingProfileNodeShare covers the ordinary case, where a
// CPU limit ABOVE the share is left alone and the result is Burstable.
func TestApplySizingProfileNodeShareLiftedLimitsReachGuaranteed(t *testing.T) {
	tmpl := profileTemplate(false)
	// Both template limits below the 15 / 4 = 3750m and 60Gi / 4 = 15Gi share.
	tmpl.PodTemplate.Spec.Containers[0].Resources.Limits = corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("1"),
		corev1.ResourceMemory: resource.MustParse("2Gi"),
		testGPU:               resource.MustParse("1"),
	}
	sizing := &v2.WorkerSizing{
		Profile: v2.SizingProfileNodeShare,
		NodeShare: &v2.NodeShareSizing{
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("15"),
				corev1.ResourceMemory: resource.MustParse("60Gi"),
			},
			WorkersPerNode: 4,
		},
	}
	out := applySizingProfile(tmpl.PodTemplate, sizing, tmpl, nil)

	res := out.Spec.Containers[0].Resources
	for _, name := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		req, lim := res.Requests[name], res.Limits[name]
		if req.Cmp(lim) != 0 {
			t.Fatalf("%s request %s != limit %s, want the lift to reach Guaranteed", name, req.String(), lim.String())
		}
	}
	if q := res.Requests[corev1.ResourceCPU]; q.String() != "3750m" {
		t.Fatalf("cpu settled at %s, want the derived share 3750m (not the template limit)", q.String())
	}
	// The GPU is still byte-identical: the lift only ever touches cpu/memory.
	if q := res.Limits[testGPU]; q.String() != "1" {
		t.Fatalf("GPU limit modified: %s", q.String())
	}
}

func TestApplySizingProfileClamps(t *testing.T) {
	tmpl := profileTemplate(false)
	sizing := &v2.WorkerSizing{
		Profile: v2.SizingProfileBinpack,
		MinRequests: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("1"),
		},
		MaxRequests: corev1.ResourceList{
			corev1.ResourceMemory: resource.MustParse("1536Mi"),
		},
	}
	out := applySizingProfile(tmpl.PodTemplate, sizing, tmpl, []v2.ContainerSizingRecommendation{confidentRec("runner")})

	res := out.Spec.Containers[0].Resources
	if q := res.Requests[corev1.ResourceCPU]; q.String() != "1" {
		t.Fatalf("cpu floor clamp = %s, want 1", q.String())
	}
	if q := res.Requests[corev1.ResourceMemory]; q.String() != "1536Mi" {
		t.Fatalf("memory ceiling clamp = %s, want 1536Mi", q.String())
	}
}

// TestApplySizingStatusProfileActiveSupersedesDrift verifies the reconciler
// reports the profile state and swaps the drift judgment for the
// SizingProfileActive reason while a profile actuates.
func TestApplySizingStatusProfileActiveSupersedesDrift(t *testing.T) {
	r := &RunnerSetReconciler{}
	rs := sizingTestSet()
	rs.Spec.Sizing = &v2.WorkerSizing{Profile: v2.SizingProfileBinpack}
	rs.Status.SizingRecommendation = []v2.ContainerSizingRecommendation{confidentRec("runner")}
	tmpl := profileTemplate(false) // oversized ask that would otherwise drift

	r.applySizingStatus(rs, tmpl)

	if rs.Status.SizingProfileState != v2.SizingProfileStateActive {
		t.Fatalf("SizingProfileState = %q, want Active", rs.Status.SizingProfileState)
	}
	cond := findSizingDrift(t, rs)
	if cond == nil || cond.Status != "False" || cond.Reason != v2.ReasonSizingProfileActive {
		t.Fatalf("SizingDrift = %+v, want False/SizingProfileActive", cond)
	}

	// Not enough history: state reports AwaitingSamples and drift is judged
	// normally against the template (which is oversized → True).
	rs2 := sizingTestSet()
	rs2.Spec.Sizing = &v2.WorkerSizing{Profile: v2.SizingProfileBinpack}
	low := confidentRec("runner")
	low.SampleCount = 25 // confident for drift…
	rs2.Status.SizingRecommendation = []v2.ContainerSizingRecommendation{low}
	tmplTwo := profileTemplate(true) // …but the dind container has no history
	r.applySizingStatus(rs2, tmplTwo)
	if rs2.Status.SizingProfileState != v2.SizingProfileStateAwaitingSamples {
		t.Fatalf("SizingProfileState = %q, want AwaitingSamples", rs2.Status.SizingProfileState)
	}
	cond = findSizingDrift(t, rs2)
	if cond == nil || cond.Reason == v2.ReasonSizingProfileActive {
		t.Fatalf("SizingDrift = %+v, want the normal drift judgment while awaiting samples", cond)
	}
}

// TestMemoryRetryPolicy: the out-of-memory retry uses the headroom each
// history profile already puts over an observed peak, and maxRequests as its ceiling;
// a profile that derives no memory limit from history gets no retry.
func TestMemoryRetryPolicy(t *testing.T) {
	ceiling := resource.MustParse("16Gi")
	cases := []struct {
		name     string
		sizing   *v2.WorkerSizing
		headroom int64
		follow   bool
	}{
		{"Binpack", &v2.WorkerSizing{Profile: v2.SizingProfileBinpack,
			MaxRequests: corev1.ResourceList{corev1.ResourceMemory: ceiling}}, 140, true},
		{"Throughput default", &v2.WorkerSizing{Profile: v2.SizingProfileThroughput,
			MaxRequests: corev1.ResourceList{corev1.ResourceMemory: ceiling}}, defaultThroughputHeadroomPercent, false},
		{"Throughput headroom", &v2.WorkerSizing{Profile: v2.SizingProfileThroughput,
			LimitHeadroomPercent: ptr.To(int32(200)), MaxRequests: corev1.ResourceList{corev1.ResourceMemory: ceiling}}, 200, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := memoryRetryPolicy(tc.sizing)
			if got == nil {
				t.Fatal("want a policy")
			}
			if got.HeadroomPercent != tc.headroom || got.RequestsFollow != tc.follow || got.Ceiling.Cmp(ceiling) != 0 {
				t.Errorf("got %+v, want headroom %d, requestsFollow %v, ceiling %s", got, tc.headroom, tc.follow, ceiling.String())
			}
		})
	}
	for _, sizing := range []*v2.WorkerSizing{
		nil,
		{Profile: v2.SizingProfileStatic},
		{Profile: v2.SizingProfileNodeShare},
	} {
		if got := memoryRetryPolicy(sizing); got != nil {
			t.Errorf("memoryRetryPolicy(%+v) = %+v, want nil", sizing, got)
		}
	}
}

// TestApplySizingProfileThroughputMemoryLimitHonoursMaxRequests: maxRequests bounds the
// limits that track a derived request, and Throughput's memory limit tracks a peak the
// job controls, so without the clamp each generation could sample a job at its last
// limit and derive one headroom-factor higher.
func TestApplySizingProfileThroughputMemoryLimitHonoursMaxRequests(t *testing.T) {
	tmpl := profileTemplate(false)
	ceiling := resource.MustParse("2Gi")
	sizing := &v2.WorkerSizing{Profile: v2.SizingProfileThroughput, MaxRequests: corev1.ResourceList{corev1.ResourceMemory: ceiling}}
	rec := confidentRec("runner")
	for gen := range 5 {
		out := applySizingProfile(tmpl.PodTemplate, sizing, tmpl, []v2.ContainerSizingRecommendation{rec})
		limit := out.Spec.Containers[0].Resources.Limits[corev1.ResourceMemory]
		if limit.Cmp(ceiling) > 0 {
			t.Fatalf("generation %d: throughput memory limit %s exceeds maxRequests.memory %s", gen, limit.String(), ceiling.String())
		}
		// The most a job held under this limit can be sampled at.
		rec.ObservedPeak[corev1.ResourceMemory] = limit
	}

	// The limit is never below the request, whichever bound sets it.
	sizing.MaxRequests[corev1.ResourceMemory] = resource.MustParse("1Gi")
	out := applySizingProfile(tmpl.PodTemplate, sizing, tmpl, []v2.ContainerSizingRecommendation{confidentRec("runner")})
	res := out.Spec.Containers[0].Resources
	if l, r := res.Limits[corev1.ResourceMemory], res.Requests[corev1.ResourceMemory]; l.Cmp(r) < 0 || l.String() != "1Gi" {
		t.Fatalf("memory limit %s, request %s, want both 1Gi", l.String(), r.String())
	}
}

// TestApplySizingProfileCapsAtThePodLimit: the API server refuses a container limit above
// the template's pod-level one, so neither history-based profile derives one.
func TestApplySizingProfileCapsAtThePodLimit(t *testing.T) {
	tmpl := profileTemplate(false)
	tmpl.PodTemplate.Spec.Resources = &corev1.ResourceRequirements{Limits: corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("400m"),
		corev1.ResourceMemory: resource.MustParse("1536Mi"),
	}}
	recs := []v2.ContainerSizingRecommendation{confidentRec("runner")}

	binpack := applySizingProfile(tmpl.PodTemplate, &v2.WorkerSizing{Profile: v2.SizingProfileBinpack}, tmpl, recs)
	res := binpack.Spec.Containers[0].Resources
	for _, rl := range []corev1.ResourceList{res.Requests, res.Limits} {
		if q := rl[corev1.ResourceCPU]; q.String() != "400m" {
			t.Fatalf("binpack cpu = %s, want the pod's 400m", q.String())
		}
		if q := rl[corev1.ResourceMemory]; q.String() != "1536Mi" {
			t.Fatalf("binpack memory = %s, want the pod's 1536Mi", q.String())
		}
	}

	throughput := applySizingProfile(tmpl.PodTemplate, &v2.WorkerSizing{Profile: v2.SizingProfileThroughput}, tmpl, recs)
	if q := throughput.Spec.Containers[0].Resources.Limits[corev1.ResourceMemory]; q.String() != "1536Mi" {
		t.Fatalf("throughput memory limit = %s, want the pod's 1536Mi over the derived 2304Mi", q.String())
	}
}

// podLevel returns pod-level resources of one CPU and memory pair each; "" sets neither.
func podLevel(reqCPU, reqMem, limCPU, limMem string) *corev1.ResourceRequirements {
	list := func(cpu, mem string) corev1.ResourceList {
		if cpu == "" {
			return nil
		}
		return corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(mem)}
	}
	return &corev1.ResourceRequirements{Requests: list(reqCPU, reqMem), Limits: list(limCPU, limMem)}
}

func TestApplySizingProfileHoldsRequestsToPodLevel(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	small := confidentRec("dind") // a quarter of the runner's request
	small.Requests = corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("125m"),
		corev1.ResourceMemory: resource.MustParse("256Mi"),
	}
	recs := []v2.ContainerSizingRecommendation{confidentRec("runner"), small}
	nodeShare := &v2.WorkerSizing{Profile: v2.SizingProfileNodeShare, NodeShare: &v2.NodeShareSizing{
		Allocatable:    corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("16"), corev1.ResourceMemory: resource.MustParse("64Gi")},
		WorkersPerNode: 4,
	}}
	throughput := &v2.WorkerSizing{Profile: v2.SizingProfileThroughput}
	cases := []struct {
		name         string
		sizing       *v2.WorkerSizing
		podLevel     *corev1.ResourceRequirements
		sidecar      string // a native sidecar's CPU and memory request, "" for none
		runner, dind [2]string
		runnerLimit  string // memory
	}{
		{"fits exactly", throughput, podLevel("625m", "1280Mi", "4", "8Gi"), "", [2]string{"500m", "1Gi"}, [2]string{"125m", "256Mi"}, "2304Mi"},
		{"cut in proportion", throughput, podLevel("500m", "1Gi", "4", "8Gi"), "", [2]string{"400m", "819Mi"}, [2]string{"100m", "204Mi"}, "2304Mi"},
		{"the pod limit stands in for no pod request", throughput, podLevel("", "", "500m", "1Gi"), "", [2]string{"400m", "819Mi"}, [2]string{"100m", "204Mi"}, "1Gi"},
		{"a request alone above the pod limit", throughput, podLevel("", "", "500m", "768Mi"), "", [2]string{"400m", "576Mi"}, [2]string{"100m", "192Mi"}, "768Mi"},
		{"less a native sidecar's", throughput, podLevel("750m", "1536Mi", "4", "8Gi"), "512Mi", [2]string{"200m", "819Mi"}, [2]string{"50m", "204Mi"}, "2304Mi"},
		{"below minRequests", &v2.WorkerSizing{Profile: v2.SizingProfileThroughput, MinRequests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}},
			podLevel("1", "8Gi", "4", "8Gi"), "", [2]string{"500m", "1Gi"}, [2]string{"500m", "256Mi"}, "2304Mi"},
		{"Binpack keeps its limits", &v2.WorkerSizing{Profile: v2.SizingProfileBinpack}, podLevel("500m", "2Gi", "4", "8Gi"), "", [2]string{"400m", "1Gi"}, [2]string{"100m", "1Gi"}, "2Gi"},
		{"NodeShare cuts the runner alone", nodeShare, podLevel("", "", "2", "10Gi"), "", [2]string{"1500m", "9Gi"}, [2]string{"500m", "1Gi"}, "9Gi"},
		{"NodeShare with nothing left", nodeShare, podLevel("250m", "512Mi", "4", "16Gi"), "", [2]string{"0", "0"}, [2]string{"500m", "1Gi"}, "8Gi"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmpl := profileTemplate(true)
			spec := &tmpl.PodTemplate.Spec
			spec.Resources = tc.podLevel
			if tc.sidecar != "" {
				spec.InitContainers = []corev1.Container{{Name: "cache", RestartPolicy: &always, Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse(tc.sidecar)}}}}
			}
			out := applySizingProfile(tmpl.PodTemplate, tc.sizing, tmpl, recs)
			// The provisioner fills an undeclared container with its defaults.
			dind := effectiveAsk(out.Spec.Containers[1].Resources)
			for i, res := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
				if q := out.Spec.Containers[0].Resources.Requests[res]; q.String() != tc.runner[i] {
					t.Errorf("runner %s request = %s, want %s", res, q.String(), tc.runner[i])
				}
				if q := dind.Requests[res]; q.String() != tc.dind[i] {
					t.Errorf("dind %s request = %s, want %s", res, q.String(), tc.dind[i])
				}
			}
			if q := out.Spec.Containers[0].Resources.Limits[corev1.ResourceMemory]; q.String() != tc.runnerLimit {
				t.Errorf("runner memory limit = %s, want %s", q.String(), tc.runnerLimit)
			}
		})
	}
}

// The product of two memory sizes overflows an int64 from about 3Gi.
func TestShareOfLargeMemory(t *testing.T) {
	q := shareOf(corev1.ResourceMemory, resource.MustParse("6Ti"), resource.MustParse("4Ti"), resource.MustParse("8Ti"))
	if q.String() != "3Ti" {
		t.Fatalf("share = %s, want 3Ti", q.String())
	}
}
