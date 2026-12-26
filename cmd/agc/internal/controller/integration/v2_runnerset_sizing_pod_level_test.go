//go:build integration

package integration_test

import (
	"context"
	"testing"

	"github.com/actions-gateway/github-actions-gateway/scaleset/scalesettest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/actions-gateway/github-actions-gateway/api/v2"
)

// TestV2_RunnerSet_ProfileRequestsFitPodLevelResources drives each profile past the
// template's pod-level resources and requires the API server to admit the worker.
func TestV2_RunnerSet_ProfileRequestsFitPodLevelResources(t *testing.T) {
	const ns = "v2-rs-sizing-pod-level"
	createNSForAGC(t, ns)
	gw := newGatewayForSet("gw", ns, "")
	require.NoError(t, k8sClient.Create(ctx, gw))
	t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), gw) })
	srv := scalesettest.New()
	t.Cleanup(srv.Close)
	r := startRunnerSetReconcilerOn(t, srv)

	list := func(cpu, mem string) corev1.ResourceList {
		return corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(mem)}
	}
	// Derives 1 CPU and 2Gi of request, a 3Gi Binpack limit, and a 2Gi peak.
	rec := func(container string) v2.ContainerSizingRecommendation {
		return v2.ContainerSizingRecommendation{
			Container: container, Requests: list("1", "2Gi"),
			Limits:       corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("3Gi")},
			ObservedPeak: list("1", "2Gi"), SampleCount: 25,
		}
	}
	nodeShare := &v2.WorkerSizing{Profile: v2.SizingProfileNodeShare,
		NodeShare: &v2.NodeShareSizing{Allocatable: list("8", "32Gi"), WorkersPerNode: 2}}
	type want struct{ reqCPU, reqMem, limCPU, limMem string }
	cases := []struct {
		set      string
		sizing   *v2.WorkerSizing
		podLevel corev1.ResourceRequirements
		runner   want
		dind     want
		qos      corev1.PodQOSClass
	}{
		{"throughput-limit", &v2.WorkerSizing{Profile: v2.SizingProfileThroughput},
			corev1.ResourceRequirements{Limits: list("1", "1536Mi")},
			want{"500m", "768Mi", "0", "1536Mi"}, want{"500m", "768Mi", "0", "1536Mi"}, corev1.PodQOSGuaranteed},
		{"throughput-request", &v2.WorkerSizing{Profile: v2.SizingProfileThroughput},
			corev1.ResourceRequirements{Requests: list("1", "3Gi"), Limits: list("4", "8Gi")},
			want{"500m", "1536Mi", "0", "3Gi"}, want{"500m", "1536Mi", "0", "3Gi"}, corev1.PodQOSBurstable},
		{"binpack-request", &v2.WorkerSizing{Profile: v2.SizingProfileBinpack},
			corev1.ResourceRequirements{Requests: list("1", "4Gi"), Limits: list("1", "4Gi")},
			want{"500m", "2Gi", "1", "3Gi"}, want{"500m", "2Gi", "1", "3Gi"}, corev1.PodQOSGuaranteed},
		{"nodeshare-limit", nodeShare,
			corev1.ResourceRequirements{Limits: list("2", "4Gi")},
			want{"1750m", "3584Mi", "1750m", "3584Mi"}, want{"250m", "512Mi", "0", "0"}, corev1.PodQOSGuaranteed},
	}
	for _, tc := range cases {
		t.Run(tc.set, func(t *testing.T) {
			tmpl := newRunnerTemplate(tc.set, ns)
			spec := &tmpl.Spec.PodTemplate.Spec
			spec.Resources = &tc.podLevel
			spec.Containers[0].Resources = corev1.ResourceRequirements{Requests: list("500m", "1Gi"), Limits: list("500m", "1Gi")}
			spec.Containers = append(spec.Containers, corev1.Container{Name: "dind", Image: "dind:test",
				Resources: corev1.ResourceRequirements{Requests: list("250m", "512Mi")}})
			require.NoError(t, k8sClient.Create(ctx, tmpl))
			if tc.sizing.Profile != v2.SizingProfileNodeShare {
				r.Sizing.(*sizingStub).Set(types.NamespacedName{Namespace: ns, Name: tc.set},
					[]v2.ContainerSizingRecommendation{rec("runner"), rec("dind")})
			}
			rs := newRunnerSet(tc.set, ns, "gw")
			rs.Spec.TemplateRef = &v2.ObjectRef{Name: tc.set}
			rs.Spec.Sizing = tc.sizing
			require.NoError(t, k8sClient.Create(ctx, rs))
			t.Cleanup(func() {
				_ = k8sClient.Delete(context.Background(), rs)
				_ = k8sClient.Delete(context.Background(), &v2.RunnerTemplate{ObjectMeta: metav1.ObjectMeta{Name: tc.set, Namespace: ns}})
			})
			waitForSizingProfileState(t, r.Client, ns, tc.set, v2.SizingProfileStateActive)

			pod := workerPodFor(t, srv, ns, tc.set)
			for name, w := range map[string]want{"runner": tc.runner, "dind": tc.dind} {
				res := containerNamed(t, pod, name).Resources
				assert.Equal(t, w, want{res.Requests.Cpu().String(), res.Requests.Memory().String(),
					res.Limits.Cpu().String(), res.Limits.Memory().String()}, name)
			}
			assert.Equal(t, tc.qos, pod.Status.QOSClass)
		})
	}
}
