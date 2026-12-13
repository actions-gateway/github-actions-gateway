//go:build integration

package integration_test

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/actions-gateway/github-actions-gateway/agc/internal/controller"
	"github.com/actions-gateway/github-actions-gateway/scaleset/scalesettest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The chart's rule fragment and the GMC's envtest policy copy, reached through
// testdata/ symlinks because both live outside this module.
var (
	agcTenantRoleRulesPath       = filepath.Join("testdata", "chartfiles", "agc-tenant-role-rules.yaml")
	agcWorkloadGuardManifestPath = filepath.Join("testdata", "admission-policy", "agc-workload-guard.yaml")
)

func installAGCTenantRoleAndWorkloadGuard(t *testing.T) {
	t.Helper()
	data, err := os.ReadFile(agcTenantRoleRulesPath)
	require.NoError(t, err)
	var rules []rbacv1.PolicyRule
	require.NoError(t, utilyaml.Unmarshal(data, &rules))
	role := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "agc-tenant-role"}, Rules: rules}
	if err := k8sClient.Create(ctx, role); err != nil && !apierrors.IsAlreadyExists(err) {
		require.NoError(t, err)
	}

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

// TestV2_RunnerSet_WorkerPodAdmittedUnderAGCWorkloadGuard provisions a worker through
// the real scale-set path with the provisioner writing as the gateway's AGC
// ServiceAccount, under the shipped agc-tenant-role and agc-workload-guard, so the
// guard is shown to admit the pods the AGC actually builds.
func TestV2_RunnerSet_WorkerPodAdmittedUnderAGCWorkloadGuard(t *testing.T) {
	const ns = "v2-rs-agc-guard"
	require.NoError(t, k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}) })

	installAGCTenantRoleAndWorkloadGuard(t)
	for _, sa := range []string{"gw-agc", "gw-worker"} {
		require.NoError(t, k8sClient.Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: sa}}))
	}
	require.NoError(t, k8sClient.Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "gw-agc"},
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: "agc-tenant-role"},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: "gw-agc", Namespace: ns}},
	}))

	cfg := rest.CopyConfig(testEnv.Config)
	cfg.Impersonate = rest.ImpersonationConfig{
		UserName: "system:serviceaccount:" + ns + ":gw-agc",
		Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:" + ns},
	}
	agc, err := client.New(cfg, client.Options{Scheme: testScheme})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		probe := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "probe", Annotations: map[string]string{corev1.ServiceAccountNameKey: "gw-worker"}},
			Type:       corev1.SecretTypeServiceAccountToken,
		}
		return apierrors.IsForbidden(agc.Create(ctx, probe))
	}, 30*time.Second, 100*time.Millisecond, "the guard must be enforcing")

	createV2SetFixture(t, ns, newRunnerSet("guarded-set", ns, "gw"))
	srv := scalesettest.New()
	t.Cleanup(srv.Close)
	startRunnerSetReconcilerOn(t, srv, func(r *controller.RunnerSetReconciler) {
		r.Provisioner.Client = agc
		r.Provisioner.WorkerSA = "gw-worker"
	})
	require.True(t, enqueueScaleSetJob(srv, "guarded-set", 15*time.Second), "a session for guarded-set should register")

	pod := waitForSetWorkerPod(t, ns, "guarded-set")
	assert.Equal(t, "gw-worker", pod.Spec.ServiceAccountName)
}
