//go:build integration

package integration_test

import (
	"io"
	"maps"
	"os"
	"slices"
	"testing"
	"time"

	v2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/onsi/gomega"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	kyvernoPlacementSample    = "testdata/policy-samples/kyverno/restrict-gag-placement.yaml"
	gatekeeperPlacementSample = "testdata/policy-samples/gatekeeper/restrict-gag-placement.yaml"

	placementPoolKey    = "cloud.google.com/gke-nodepool"
	placementNS         = "tenant-a" // the namespace the Gatekeeper sample names
	placementSystemPool = "gag-system"
	placementEgressPool = "pool-tenant-a"
	placementWorkerPool = "gag-workers"
)

// placementPods returns the pods a tenant namespace holds. The AGC and proxy pods
// come from the Deployments the GMC builds, so their labels are the stamped ones; the
// worker's labels are the AGC's (cmd/agc/internal/provisioner, buildPod).
func placementPods(t *testing.T) map[string]*corev1.Pod {
	t.Helper()
	createGitHubAppSecret(t, placementNS, "github-app")
	ep := newV2EgressProxyObject("shared", placementNS)
	require.NoError(t, k8sClient.Create(ctx, ep))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, ep) })
	ag := newV2GatewayWired("gw", placementNS, "github-app", "shared")
	require.NoError(t, k8sClient.Create(ctx, ag))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, ag) })
	startEgressProxyReconciler(t, nil)
	startActionsGatewayV2Reconciler(t)

	fromDeployment := func(name string) *corev1.Pod {
		var dep appsv1.Deployment
		require.Eventually(t, func() bool {
			return k8sClient.Get(ctx, types.NamespacedName{Namespace: placementNS, Name: name}, &dep) == nil
		}, 15*time.Second, 100*time.Millisecond, "Deployment %s should be created", name)
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: placementNS, Labels: dep.Spec.Template.Labels},
			Spec:       dep.Spec.Template.Spec,
		}
	}
	worker := newPod(placementNS, "worker", "default", false)
	worker.Labels = map[string]string{
		"actions-gateway/component":   "workload",
		"app.kubernetes.io/component": "runner",
	}
	return map[string]*corev1.Pod{
		"agc":        fromDeployment("gw-agc"),
		"proxy":      fromDeployment("shared-proxy"),
		"worker":     worker,
		"unlabelled": newPod(placementNS, "unlabelled", "default", false),
	}
}

var placementWant = map[string]string{
	"agc":        placementSystemPool,
	"proxy":      placementEgressPool,
	"worker":     placementWorkerPool,
	"unlabelled": placementWorkerPool,
}

func readSampleDocs(t *testing.T, path string) []*unstructured.Unstructured {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	var docs []*unstructured.Unstructured
	dec := utilyaml.NewYAMLOrJSONDecoder(f, 4096)
	for {
		u := &unstructured.Unstructured{}
		if err := dec.Decode(u); err == io.EOF {
			return docs
		} else {
			require.NoError(t, err)
		}
		if len(u.Object) > 0 {
			docs = append(docs, u)
		}
	}
}

// installAsAdmissionPolicy installs a Kyverno CEL policy as the Kubernetes admission
// policy it extends, enforcing. It fails on a spec field Kubernetes does not have,
// other than the two Kyverno-only ones that do not change what a pod request gets.
func installAsAdmissionPolicy(t *testing.T, policy *unstructured.Unstructured) {
	t.Helper()
	kinds := map[string]struct{ version, kind string }{
		"MutatingPolicy":   {"v1beta1", "MutatingAdmissionPolicy"},
		"ValidatingPolicy": {"v1", "ValidatingAdmissionPolicy"},
	}
	target, ok := kinds[policy.GetKind()]
	require.True(t, ok, "unexpected kind %s in the Kyverno sample", policy.GetKind())

	spec := maps.Clone(policy.Object["spec"].(map[string]any))
	delete(spec, "autogen")
	delete(spec, "validationActions")
	bindingSpec := map[string]any{"policyName": policy.GetName()}
	if target.kind == "MutatingAdmissionPolicy" {
		spec["reinvocationPolicy"] = "Never"
	} else {
		bindingSpec["validationActions"] = []any{"Deny"}
	}
	for _, obj := range []*unstructured.Unstructured{
		{Object: map[string]any{"kind": target.kind, "spec": spec}},
		{Object: map[string]any{"kind": target.kind + "Binding", "spec": bindingSpec}},
	} {
		obj.SetAPIVersion("admissionregistration.k8s.io/" + target.version)
		obj.SetName(policy.GetName())
		require.NoError(t, k8sClient.Create(ctx, obj, client.FieldValidation(metav1.FieldValidationStrict)))
		t.Cleanup(func() { _ = k8sClient.Delete(ctx, obj) })
	}
}

// admit submits a copy of pod as a dry-run create and returns what admission made of it.
func admit(pod *corev1.Pod) (*corev1.Pod, error) {
	got := pod.DeepCopy()
	err := k8sClient.Create(ctx, got, client.DryRunAll)
	return got, err
}

// TestPlacementSamples evaluates the shipped placement samples against the pods the
// controllers really build. The Kyverno policies run in the API server, as the
// admission policies their types extend. No Gatekeeper engine is available here, so
// only its pins' selectors are evaluated, not its Rego.
func TestPlacementSamples(t *testing.T) {
	createNamespaceWithLabels(t, placementNS, map[string]string{
		v2.TenantNamespaceMarkerLabel:              v2.TenantNamespaceMarkerValue,
		"actions-gateway.com/controller-node-pool": placementSystemPool,
		"actions-gateway.com/egress-node-pool":     placementEgressPool,
		"actions-gateway.com/worker-node-pool":     placementWorkerPool,
	})
	pods := placementPods(t)

	t.Run("gatekeeper pins", func(t *testing.T) { checkGatekeeperPins(t, pods) })

	for _, doc := range readSampleDocs(t, kyvernoPlacementSample) {
		matchPolicy, _, err := unstructured.NestedString(doc.Object, "spec", "matchConstraints", "matchPolicy")
		require.NoError(t, err)
		assert.Equal(t, "Exact", matchPolicy, "%s must not share a Kyverno webhook with other policies", doc.GetName())
		installAsAdmissionPolicy(t, doc)
	}
	keyless := pods["worker"].DeepCopy()
	keyless.Spec.Tolerations = []corev1.Toleration{{Operator: corev1.TolerationOpExists}}
	gomega.NewWithT(t).Eventually(func(g gomega.Gomega) {
		got, err := admit(pods["worker"])
		g.Expect(err).NotTo(gomega.HaveOccurred())
		g.Expect(got.Spec.NodeSelector).To(gomega.HaveKey(placementPoolKey))
		_, err = admit(keyless)
		g.Expect(err).To(gomega.MatchError(gomega.ContainSubstring("tolerates every taint")))
	}, 30*time.Second, 200*time.Millisecond).Should(gomega.Succeed(), "both policies must be in force")

	t.Run("kyverno pins", func(t *testing.T) { checkKyvernoPins(t, pods) })
	t.Run("kyverno tolerations", func(t *testing.T) { checkKyvernoTolerations(t, pods) })
}

func checkGatekeeperPins(t *testing.T, pods map[string]*corev1.Pod) {
	got := map[string][]string{}
	for _, doc := range readSampleDocs(t, gatekeeperPlacementSample) {
		if doc.GetKind() != "Assign" {
			continue
		}
		location, _, err := unstructured.NestedString(doc.Object, "spec", "location")
		require.NoError(t, err)
		assert.Equal(t, `spec.nodeSelector."`+placementPoolKey+`"`, location)
		pool, _, err := unstructured.NestedString(doc.Object, "spec", "parameters", "assign", "value")
		require.NoError(t, err)
		namespaces, _, err := unstructured.NestedStringSlice(doc.Object, "spec", "match", "namespaces")
		require.NoError(t, err)
		assert.Contains(t, namespaces, placementNS)

		raw, found, err := unstructured.NestedMap(doc.Object, "spec", "match", "labelSelector")
		require.NoError(t, err)
		require.True(t, found, "%s must select pods by label", doc.GetName())
		var ls metav1.LabelSelector
		require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructuredWithValidation(raw, &ls, true))
		selector, err := metav1.LabelSelectorAsSelector(&ls)
		require.NoError(t, err)
		for name, pod := range pods {
			if selector.Matches(labels.Set(pod.Labels)) {
				got[name] = append(got[name], pool)
			}
		}
	}
	for name, want := range placementWant {
		assert.Equal(t, []string{want}, got[name], "pools pinned on the %s pod", name)
	}
}

func checkKyvernoPins(t *testing.T, pods map[string]*corev1.Pod) {
	for name, want := range placementWant {
		got, err := admit(pods[name])
		require.NoError(t, err, name)
		assert.Equal(t, map[string]string{placementPoolKey: want}, got.Spec.NodeSelector, name)

		// The author's own keys survive, and the author's pool does not.
		authored := pods[name].DeepCopy()
		authored.Spec.NodeSelector = map[string]string{"disk": "ssd", placementPoolKey: "pool-tenant-b"}
		got, err = admit(authored)
		require.NoError(t, err, name)
		assert.Equal(t, map[string]string{"disk": "ssd", placementPoolKey: want}, got.Spec.NodeSelector, name)
	}

	const unassigned = "placement-unassigned"
	createNamespaceWithLabels(t, unassigned, map[string]string{v2.TenantNamespaceMarkerLabel: v2.TenantNamespaceMarkerValue})
	got, err := admit(newPod(unassigned, "any", "default", false))
	require.NoError(t, err)
	assert.Empty(t, got.Spec.NodeSelector, "a namespace with no pool label is left alone")
}

func checkKyvernoTolerations(t *testing.T, pods map[string]*corev1.Pod) {
	all := slices.Sorted(maps.Keys(pods))
	nonWorkers := slices.DeleteFunc(slices.Clone(all), func(name string) bool { return name == "worker" })
	const (
		anyTaint    = "tolerates every taint"
		workerTaint = "Only a GAG worker pod"
	)
	for _, tc := range []struct {
		name   string
		tol    corev1.Toleration
		denied []string
		reason string
	}{
		{"keyless Exists", corev1.Toleration{Operator: "Exists"}, all, anyTaint},
		{"keyless Exists with an effect", corev1.Toleration{Operator: "Exists", Effect: "NoSchedule"}, all, anyTaint},
		{"worker taint, Equal", corev1.Toleration{Key: "dedicated", Operator: "Equal", Value: "gag-workers"}, nonWorkers, workerTaint},
		{"worker taint, default operator", corev1.Toleration{Key: "dedicated", Value: "gag-workers"}, nonWorkers, workerTaint},
		{"worker taint, one effect", corev1.Toleration{Key: "dedicated", Value: "gag-workers", Effect: "NoSchedule"}, nonWorkers, workerTaint},
		{"worker taint key, Exists", corev1.Toleration{Key: "dedicated", Operator: "Exists"}, nonWorkers, workerTaint},
		{"another pool's value", corev1.Toleration{Key: "dedicated", Operator: "Equal", Value: "tenant-a"}, nil, ""},
		{"another key", corev1.Toleration{Key: "node.kubernetes.io/not-ready", Operator: "Exists"}, nil, ""},
	} {
		for _, name := range all {
			pod := pods[name].DeepCopy()
			pod.Spec.Tolerations = []corev1.Toleration{tc.tol}
			_, err := admit(pod)
			if slices.Contains(tc.denied, name) {
				assert.ErrorContains(t, err, tc.reason, "%s on the %s pod", tc.name, name)
			} else {
				assert.NoError(t, err, "%s on the %s pod", tc.name, name)
			}
		}
	}
}
