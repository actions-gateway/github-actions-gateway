//go:build integration

package integration_test

import (
	"strings"
	"sync"
	"testing"

	gmcv2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// warningCollector keeps every admission warning the apiserver returns.
type warningCollector struct {
	mu  sync.Mutex
	got []string
}

func (w *warningCollector) HandleWarningHeader(code int, _ string, text string) {
	if code != 299 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.got = append(w.got, text)
}

// take returns the warnings seen since the last call.
func (w *warningCollector) take() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	got := w.got
	w.got = nil
	return got
}

func newWarningClient(t *testing.T) (client.Client, *warningCollector) {
	t.Helper()
	w := &warningCollector{}
	cfg := rest.CopyConfig(testEnv.Config)
	cfg.WarningHandler = w
	c, err := client.New(cfg, client.Options{Scheme: testScheme})
	require.NoError(t, err)
	return c, w
}

// TestV2_GitHubHostWarning_FQDNPool: a gateway or RunnerSet binding an FQDN-mode
// pool to a GitHub host the suite's egress allowlist does not cover is admitted with
// a warning naming the host and the flag, on create and on an update that leaves the
// binding alone; an allowlisted host is admitted silently.
func TestV2_GitHubHostWarning_FQDNPool(t *testing.T) {
	const (
		ns           = "v2-github-host-warning"
		unlistedHost = "ghes.unlisted.example"
	)
	createNamespace(t, ns)
	c, warnings := newWarningClient(t)

	pool := &gmcv2.EgressProxy{
		ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: ns},
		Spec:       gmcv2.EgressProxySpec{EgressPolicyMode: gmcv2.EgressPolicyModeFQDN},
	}
	require.NoError(t, k8sClient.Create(ctx, pool))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, pool) })

	unlisted := newV2GatewayWired("unlisted", ns, "github-app", "pool")
	unlisted.Spec.GitHubURL = "https://" + unlistedHost + "/example-org"
	require.NoError(t, c.Create(ctx, unlisted), "a warning must never refuse the write")
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, unlisted) })
	got := warnings.take()
	require.Len(t, got, 1)
	assert.Contains(t, got[0], "spec.defaultProxyRef")
	assert.Contains(t, got[0], `"`+unlistedHost+`"`)
	assert.Contains(t, got[0], "--allowed-egress-fqdns")

	var stored gmcv2.ActionsGateway
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "unlisted"}, &stored))
	stored.Labels = map[string]string{"edited": "yes"}
	require.NoError(t, c.Update(ctx, &stored), "an update that leaves the binding as stored must be admitted")
	got = warnings.take()
	require.Len(t, got, 1, "the stored binding is warned again")
	assert.Contains(t, got[0], unlistedHost)

	rs := &gmcv2.RunnerSet{
		ObjectMeta: metav1.ObjectMeta{Name: "set", Namespace: ns},
		Spec: gmcv2.RunnerSetSpec{
			GatewayRef:   gmcv2.ObjectRef{Name: "unlisted"},
			RunnerLabels: []string{"github-host-warning-test"},
		},
	}
	require.NoError(t, c.Create(ctx, rs))
	t.Cleanup(func() { _ = client.IgnoreNotFound(k8sClient.Delete(ctx, rs)) })
	got = warnings.take()
	require.Len(t, got, 1)
	assert.True(t, strings.HasPrefix(got[0], `spec.gatewayRef (ActionsGateway "unlisted" spec.defaultProxyRef)`), got[0])

	// The suite allowlists ghes.example.com.
	listed := newV2GatewayWired("listed", ns, "github-app", "pool")
	listed.Spec.GitHubURL = "https://ghes.example.com/example-org"
	require.NoError(t, c.Create(ctx, listed))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, listed) })
	assert.Empty(t, warnings.take())
}
