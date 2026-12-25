//go:build integration

package integration_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

const (
	upgradeCheckRelease = "gag"
	upgradeCheckNS      = "gmc-system"
	zeroDigest          = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
	guardPolicyName     = "gmc-agc-workload-guard"
)

// chartUpgrade renders a `helm upgrade` of the chart against a live API server, so
// that .Release.IsUpgrade holds and the chart's lookups read the cluster.
type chartUpgrade struct {
	kubeconfig string
	chart      string
}

func (c chartUpgrade) helm(t *testing.T, args ...string) (string, error) {
	t.Helper()
	args = append(args, "--kubeconfig", c.kubeconfig, "--namespace", upgradeCheckNS)
	//nolint:gosec // G204: constant binary, the test's own arguments.
	out, err := exec.CommandContext(ctx, "helm", args...).CombinedOutput()
	return string(out), err
}

func (c chartUpgrade) run(t *testing.T, sets ...string) (string, error) {
	t.Helper()
	args := []string{"upgrade", upgradeCheckRelease, c.chart, "--dry-run=server", "--set", "certManager.enabled=false"}
	for _, image := range []string{"gmc", "agc", "proxy", "wrapper"} {
		args = append(args, "--set-string", image+".image.digest="+zeroDigest)
	}
	for _, s := range sets {
		args = append(args, "--set", s)
	}
	return c.helm(t, args...)
}

// newChartUpgrade starts an API server of its own: the check reads every
// ServiceAccount in the cluster, and the shared one holds other tests' *-agc.
func newChartUpgrade(t *testing.T) (chartUpgrade, client.Client) {
	t.Helper()
	env := &envtest.Environment{CRDDirectoryPaths: []string{"testdata/chart/crds"}, ErrorIfCRDPathMissing: true}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { _ = env.Stop() })
	c, err := client.New(cfg, client.Options{Scheme: testScheme})
	require.NoError(t, err)

	dir := t.TempDir()
	up := chartUpgrade{kubeconfig: filepath.Join(dir, "kubeconfig"), chart: filepath.Join(dir, "chart")}
	require.NoError(t, os.WriteFile(up.kubeconfig, env.KubeConfig, 0o600))
	// Read by this process, so that the test cache sees a change of the chart.
	require.NoError(t, os.CopyFS(up.chart, os.DirFS("testdata/chart")))

	// A release with nothing in it stands in for the one an operator is running.
	stub := filepath.Join(dir, "stub")
	require.NoError(t, os.MkdirAll(stub, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(stub, "Chart.yaml"), []byte("apiVersion: v2\nname: actions-gateway\nversion: 0.0.1\n"), 0o600))
	out, err := up.helm(t, "install", upgradeCheckRelease, stub, "--create-namespace")
	require.NoError(t, err, out)
	return up, c
}

func tokenVolume(name string) corev1.Volume {
	return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
		Sources: []corev1.VolumeProjection{{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: "token"}}},
	}}}
}

// TestChart_UpgradeCheck verifies that the upgrade which first installs
// agc-workload-guard is refused when the policy would break something already in the
// cluster, names it, and is not refused for a gateway's own objects.
func TestChart_UpgradeCheck(t *testing.T) {
	up, c := newChartUpgrade(t)

	const ns = "team-a"
	require.NoError(t, c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}))
	require.NoError(t, c.Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
		Namespace: ns, Name: "gw-agc", Labels: map[string]string{"app.kubernetes.io/managed-by": "actions-gateway-gmc"},
	}}))

	add := func(t *testing.T, obj client.Object) {
		t.Helper()
		require.NoError(t, c.Create(ctx, obj))
		t.Cleanup(func() { _ = c.Delete(ctx, obj, client.GracePeriodSeconds(0)) })
	}
	gatewayPod := func(name string, volumes ...corev1.Volume) *corev1.Pod {
		pod := newPod(ns, name, "gw-agc", true)
		pod.Labels = map[string]string{"actions-gateway/component": "workload"}
		pod.Spec.Volumes = volumes
		return pod
	}
	foreignSA := func() *corev1.ServiceAccount {
		return &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "build-agc"}}
	}
	allowed := func(t *testing.T, sets ...string) {
		t.Helper()
		out, err := up.run(t, sets...)
		require.NoError(t, err, out)
		assert.Contains(t, out, "name: "+guardPolicyName, "the policy must be in the render")
	}
	refused := func(t *testing.T, wants ...string) string {
		t.Helper()
		out, err := up.run(t)
		require.Error(t, err, out)
		for _, want := range append(wants, "Nothing has been changed", "skipUpgradeCheck=true") {
			assert.Contains(t, out, want)
		}
		return out
	}

	t.Run("a gateway's own token volumes are allowed", func(t *testing.T) {
		add(t, gatewayPod("gw-agc-0", tokenVolume("kube-api-access-x7k2p"), tokenVolume("vault-token")))
		allowed(t)
	})

	t.Run("an injected token is refused", func(t *testing.T) {
		add(t, gatewayPod("gw-agc-0", tokenVolume("istio-token")))
		out := refused(t, ns+"/gw-agc-0 (volume istio-token)", "allowProjectedTokens=true")
		assert.NotContains(t, out, "end in -agc and are not")
		allowed(t, "admissionPolicy.agcWorkloadGuard.allowProjectedTokens=true")
		allowed(t, "admissionPolicy.agcWorkloadGuard.skipUpgradeCheck=true")
	})

	t.Run("a finished pod or one of another workload is not evidence", func(t *testing.T) {
		done := gatewayPod("worker-done", tokenVolume("istio-token"))
		add(t, done)
		done.Status.Phase = corev1.PodSucceeded
		require.NoError(t, c.Status().Update(ctx, done))
		other := gatewayPod("app", tokenVolume("istio-token"))
		other.Labels = nil
		add(t, other)
		allowed(t)
	})

	t.Run("a ServiceAccount that is not a gateway's is refused", func(t *testing.T) {
		add(t, foreignSA())
		out := refused(t, ns+"/build-agc")
		assert.NotContains(t, out, ns+"/gw-agc")
		assert.NotContains(t, out, "A webhook adds")
		allowed(t, "admissionPolicy.agcWorkloadGuard.skipUpgradeCheck=true")
	})

	t.Run("both are reported at once", func(t *testing.T) {
		add(t, foreignSA())
		add(t, gatewayPod("gw-agc-0", tokenVolume("linkerd-identity-token")))
		refused(t, ns+"/build-agc", ns+"/gw-agc-0 (volume linkerd-identity-token)")
	})

	t.Run("nothing is checked where the policy is disabled or already installed", func(t *testing.T) {
		add(t, foreignSA())
		out, err := up.run(t, "admissionPolicy.enabled=false")
		require.NoError(t, err, out)
		refused(t, ns+"/build-agc")
		add(t, &admissionregistrationv1.ValidatingAdmissionPolicy{
			// Helm refuses to take over an object without its own ownership metadata.
			ObjectMeta: metav1.ObjectMeta{
				Name:   guardPolicyName,
				Labels: map[string]string{"app.kubernetes.io/managed-by": "Helm"},
				Annotations: map[string]string{
					"meta.helm.sh/release-name":      upgradeCheckRelease,
					"meta.helm.sh/release-namespace": upgradeCheckNS,
				},
			},
			Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
				MatchConstraints: &admissionregistrationv1.MatchResources{ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
						Rule:       admissionregistrationv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"pods"}},
					},
				}}},
				Validations: []admissionregistrationv1.Validation{{Expression: "true"}},
			},
		})
		allowed(t)
	})
}
