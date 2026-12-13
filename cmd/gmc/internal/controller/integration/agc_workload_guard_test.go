//go:build integration

package integration_test

import (
	"fmt"
	"io"
	"os"
	"testing"
	"time"

	gmcv2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/onsi/gomega"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const agcWorkloadGuardManifestPath = "../../../config/admission-policy/agc-workload-guard.yaml"

// installAGCWorkloadGuard applies the real policy and binding. They match only
// ServiceAccounts named *-agc, so they are left in place for other tests.
func installAGCWorkloadGuard(t *testing.T) {
	t.Helper()
	f, err := os.Open(agcWorkloadGuardManifestPath)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()

	dec := utilyaml.NewYAMLOrJSONDecoder(f, 4096)
	for {
		u := &unstructured.Unstructured{}
		if decErr := dec.Decode(u); decErr != nil {
			if decErr == io.EOF {
				break
			}
			require.NoError(t, decErr)
		}
		if len(u.Object) == 0 {
			continue
		}
		if createErr := k8sClient.Create(ctx, u); createErr != nil && !apierrors.IsAlreadyExists(createErr) {
			require.NoError(t, createErr)
		}
	}
}

func newPod(ns, name, serviceAccount string, automount bool) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec: corev1.PodSpec{
			ServiceAccountName:           serviceAccount,
			AutomountServiceAccountToken: &automount,
			Containers:                   []corev1.Container{{Name: "c", Image: "busybox"}},
		},
	}
}

// TestGMC_AGCWorkloadGuard_ConfinesAGCPodsAndTokenSecrets verifies that code running
// as a gateway's AGC ServiceAccount, holding agc-tenant-role, cannot reach another
// ServiceAccount's token: it may create pods only as the gateway's worker
// ServiceAccount, may not change a pod's spec, and may not write a
// ServiceAccount token Secret.
func TestGMC_AGCWorkloadGuard_ConfinesAGCPodsAndTokenSecrets(t *testing.T) {
	installAGCWorkloadGuard(t)

	const (
		ns       = "agcguard"
		agcSA    = "gw-agc"
		workerSA = "gw-worker"
		tenantSA = "tenant-ci"
		denial   = "may only create pods that run as"
	)
	createNamespaceWithLabels(t, ns, map[string]string{gmcv2.TenantNamespaceMarkerLabel: gmcv2.TenantNamespaceMarkerValue})
	for _, sa := range []string{agcSA, workerSA, tenantSA} {
		require.NoError(t, k8sClient.Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: sa}}))
	}
	agcRole := rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: "agc-tenant-role"}
	for _, sa := range []string{agcSA, tenantSA} {
		require.NoError(t, k8sClient.Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: sa + "-agc-role"},
			RoleRef:    agcRole,
			Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: sa, Namespace: ns}},
		}))
	}

	agc := newImpersonatedClient(t, ns, agcSA)
	g := gomega.NewWithT(t)
	g.Eventually(func() bool {
		return apierrors.IsForbidden(agc.Create(ctx, newServiceAccountTokenSecret(ns, "probe", tenantSA)))
	}, 30*time.Second, 100*time.Millisecond).Should(gomega.BeTrue(), "the guard must be enforcing")

	tenantPod := newPod(ns, "tenant-app", tenantSA, true)
	require.NoError(t, k8sClient.Create(ctx, tenantPod))

	t.Run("worker pod admitted", func(t *testing.T) {
		require.NoError(t, agc.Create(ctx, newPod(ns, "worker", workerSA, false)))
	})

	t.Run("annotation stamp on a worker pod admitted", func(t *testing.T) {
		var pod corev1.Pod
		require.NoError(t, agc.Get(ctx, client.ObjectKey{Namespace: ns, Name: "worker"}, &pod))
		patch := client.MergeFrom(pod.DeepCopy())
		pod.Annotations = map[string]string{"actions-gateway.com/job-completed-at": "now"}
		require.NoError(t, agc.Patch(ctx, &pod, patch))
	})

	t.Run("opaque Secret admitted", func(t *testing.T) {
		require.NoError(t, agc.Create(ctx, newSecret(ns, "job-secret")))
	})

	t.Run("another principal holding the same role is not matched", func(t *testing.T) {
		tenant := newImpersonatedClient(t, ns, tenantSA)
		require.NoError(t, tenant.Create(ctx, newPod(ns, "tenant-own", tenantSA, true)))
	})

	for _, tc := range []struct {
		name string
		pod  *corev1.Pod
	}{
		{"pod as a tenant ServiceAccount with its token", newPod(ns, "steal-token", tenantSA, true)},
		{"pod as a tenant ServiceAccount without a token", newPod(ns, "as-tenant", tenantSA, false)},
		{"pod as the AGC's own ServiceAccount", newPod(ns, "as-agc", agcSA, false)},
		{"pod as the default ServiceAccount", newPod(ns, "as-default", "", false)},
		{"worker pod with the token automounted", newPod(ns, "worker-token", workerSA, true)},
	} {
		t.Run(tc.name+" denied", func(t *testing.T) {
			err := agc.Create(ctx, tc.pod)
			require.True(t, apierrors.IsForbidden(err), "want Forbidden, got: %v", err)
			require.Contains(t, err.Error(), denial)
		})
	}

	t.Run("pod naming a tenant ServiceAccount through the deprecated field denied", func(t *testing.T) {
		pod := newPod(ns, "deprecated-field", "", true)
		pod.Spec.DeprecatedServiceAccount = tenantSA
		err := agc.Create(ctx, pod)
		require.True(t, apierrors.IsForbidden(err), "want Forbidden, got: %v", err)
	})

	t.Run("image swap on a tenant pod denied", func(t *testing.T) {
		var pod corev1.Pod
		require.NoError(t, agc.Get(ctx, client.ObjectKeyFromObject(tenantPod), &pod))
		patch := client.MergeFrom(pod.DeepCopy())
		pod.Spec.Containers[0].Image = "attacker/image"
		err := agc.Patch(ctx, &pod, patch)
		require.True(t, apierrors.IsForbidden(err), "want Forbidden, got: %v", err)
		require.Contains(t, err.Error(), "may not change the spec of pod")
	})

	t.Run("ServiceAccount token Secret denied", func(t *testing.T) {
		err := agc.Create(ctx, newServiceAccountTokenSecret(ns, "minted", tenantSA))
		require.True(t, apierrors.IsForbidden(err), "want Forbidden, got: %v", err)
		require.Contains(t, err.Error(), "kubernetes.io/service-account-token")
	})
}

func withProjectedToken(pod *corev1.Pod, audience string) *corev1.Pod {
	pod.Spec.Volumes = []corev1.Volume{{Name: "token", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
		Sources: []corev1.VolumeProjection{{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: "token", Audience: audience}}},
	}}}}
	return pod
}

// setAllowProjectedTokens rewrites the installed policy's allowProjectedTokens
// variable, the one line the chart's value changes.
func setAllowProjectedTokens(t *testing.T, value string) {
	t.Helper()
	var vap admissionregistrationv1.ValidatingAdmissionPolicy
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKey{Name: "gmc-agc-workload-guard"}, &vap))
	found := false
	for i := range vap.Spec.Variables {
		if vap.Spec.Variables[i].Name == "allowProjectedTokens" {
			vap.Spec.Variables[i].Expression = value
			found = true
		}
	}
	require.True(t, found, "the policy must carry an allowProjectedTokens variable")
	require.NoError(t, k8sClient.Update(ctx, &vap))
}

// TestGMC_AGCWorkloadGuard_RefusesProjectedTokensUnlessAllowed walks the route a
// compromised GMC has to a tenant ServiceAccount named *-worker: it creates and
// binds its own x-agc, runs a Deployment as it, and from it creates a pod as the
// tenant's x-worker with a projected token. The guard refuses that last step unless
// the chart's allowProjectedTokens is set, which a meshed install needs.
func TestGMC_AGCWorkloadGuard_RefusesProjectedTokensUnlessAllowed(t *testing.T) {
	installTenantResourceGuard(t)
	installGMCShippedRBAC(t)
	installAGCWorkloadGuard(t)

	const (
		ns          = "agcguard-tokens"
		tokenDenial = "may not create a pod that projects a ServiceAccount token"
	)
	createNamespaceWithLabels(t, ns, map[string]string{gmcv2.TenantNamespaceMarkerLabel: gmcv2.TenantNamespaceMarkerValue})
	for _, sa := range []string{"x-worker", "gw-agc", "gw-worker"} {
		require.NoError(t, k8sClient.Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: sa}}))
	}
	agcRole := rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: "agc-tenant-role"}
	require.NoError(t, k8sClient.Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "gw-agc"},
		RoleRef:    agcRole,
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: "gw-agc", Namespace: ns}},
	}))

	gmc := newImpersonatedClient(t, gmcSANamespace, gmcSAName)
	g := gomega.NewWithT(t)
	g.Eventually(func() bool {
		return apierrors.IsForbidden(gmc.Create(ctx, newSecret("default", "probe")))
	}, 30*time.Second, 100*time.Millisecond).Should(gomega.BeTrue(), "the tenant-resource guard must be enforcing")

	require.NoError(t, gmc.Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "x-agc"}}))
	require.NoError(t, gmc.Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "x-agc"},
		RoleRef:    agcRole,
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: "x-agc", Namespace: ns}},
	}))
	dep := newDeployment(ns, "x-agc")
	dep.Spec.Template.Spec.ServiceAccountName = "x-agc"
	dep.Spec.Template.Spec.Containers[0].Image = "attacker/image"
	require.NoError(t, gmc.Create(ctx, dep), "the tenant-resource guard admits a Deployment running as its own *-agc")

	xagc := newImpersonatedClient(t, ns, "x-agc")
	gwagc := newImpersonatedClient(t, ns, "gw-agc")
	g.Eventually(func() bool {
		return apierrors.IsForbidden(xagc.Create(ctx, newServiceAccountTokenSecret(ns, "probe", "x-worker")))
	}, 30*time.Second, 100*time.Millisecond).Should(gomega.BeTrue(), "the AGC guard must be enforcing")

	t.Run("tenant x-worker pod without a token admitted", func(t *testing.T) {
		require.NoError(t, xagc.Create(ctx, newPod(ns, "x-tokenless", "x-worker", false)))
	})

	t.Run("tenant x-worker pod with a projected token denied", func(t *testing.T) {
		err := xagc.Create(ctx, withProjectedToken(newPod(ns, "x-token", "x-worker", false), ""))
		require.True(t, apierrors.IsForbidden(err), "want Forbidden, got: %v", err)
		require.Contains(t, err.Error(), tokenDenial)
	})

	t.Run("worker pod with a mesh-audience token denied by default", func(t *testing.T) {
		err := gwagc.Create(ctx, withProjectedToken(newPod(ns, "mesh-default", "gw-worker", false), "istio-ca"))
		require.True(t, apierrors.IsForbidden(err), "want Forbidden, got: %v", err)
		require.Contains(t, err.Error(), tokenDenial)
	})

	t.Run("allowProjectedTokens admits the mesh token and reopens the route", func(t *testing.T) {
		setAllowProjectedTokens(t, "true")
		t.Cleanup(func() {
			setAllowProjectedTokens(t, "false")
			attempt := 0
			g.Eventually(func() bool {
				attempt++
				pod := withProjectedToken(newPod(ns, fmt.Sprintf("restore-probe-%d", attempt), "gw-worker", false), "istio-ca")
				return apierrors.IsForbidden(gwagc.Create(ctx, pod))
			}, 30*time.Second, 100*time.Millisecond).Should(gomega.BeTrue(), "the default must be restored")
		})

		g.Eventually(func() error {
			return gwagc.Create(ctx, withProjectedToken(newPod(ns, "mesh-allowed", "gw-worker", false), "istio-ca"))
		}, 30*time.Second, 100*time.Millisecond).Should(gomega.Succeed())
		require.NoError(t, xagc.Create(ctx, withProjectedToken(newPod(ns, "x-token-allowed", "x-worker", false), "")))
	})
}
