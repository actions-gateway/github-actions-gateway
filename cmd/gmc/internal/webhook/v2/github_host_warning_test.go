package v2

import (
	"context"
	"errors"
	"testing"

	agcv2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/actions-gateway/github-actions-gateway/gmc/internal/allowlist"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const ghesURL = "https://ghes.corp.example/my-org"

// proxyUnreadable reads through to its Reader for every kind but EgressProxy,
// whose Get fails, so the warning's own read fails while every guard that does
// not read the proxy still runs.
type proxyUnreadable struct{ client.Reader }

func (r proxyUnreadable) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*agcv2.EgressProxy); ok {
		return errors.New("apiserver unavailable")
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

func fqdnProxy(namespace, name string) *agcv2.EgressProxy {
	return &agcv2.EgressProxy{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec:       agcv2.EgressProxySpec{EgressPolicyMode: agcv2.EgressPolicyModeFQDN},
	}
}

func settled(gw *agcv2.ActionsGateway) *agcv2.ActionsGateway {
	gw.Status.ObservedGeneration = 1
	return gw
}

func TestActionsGatewayWebhook_GitHubHostWarning(t *testing.T) {
	ctx := context.Background()
	covers := allowlist.NewEgressDestination([]string{"corp.example"}, nil)

	cases := []struct {
		name      string
		url       string
		proxy     *agcv2.EgressProxy
		allowlist *allowlist.EgressDestinationAllowlist
		want      []string // substrings of the single warning; nil for none
	}{
		{name: "FQDN pool, uncovered GHES host", url: ghesURL, proxy: fqdnProxy("team-a", "ep"),
			want: []string{"spec.defaultProxyRef", `"ghes.corp.example"`, `EgressProxy "ep"`, "--allowed-egress-fqdns"}},
		{name: "allowlist covers the host", url: ghesURL, proxy: fqdnProxy("team-a", "ep"), allowlist: covers},
		{name: "CIDR pool", url: ghesURL, proxy: proxyWithNoProxy("team-a", "ep")},
		{name: "public GitHub", url: "https://github.com/my-org", proxy: fqdnProxy("team-a", "ep")},
		{name: "IPv6 literal host", url: "https://[fd00::1]/my-org", proxy: fqdnProxy("team-a", "ep"), allowlist: covers,
			want: []string{`"fd00::1"`, "not a DNS hostname", "by hostname in the ActionsGateway's spec.githubURL"}},
		{name: "operator-maintained policy, CONNECT allowlist only", url: ghesURL,
			proxy: &agcv2.EgressProxy{
				ObjectMeta: metav1.ObjectMeta{Name: "ep", Namespace: "team-a"},
				Spec:       agcv2.EgressProxySpec{ManagedNetworkPolicy: ptr.To(false), DestinationFQDNs: []string{"golang.org"}},
			},
			want: []string{`"ghes.corp.example"`}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := &ActionsGatewayCustomValidator{reader: fakeReader(t, tc.proxy), egressAllowlist: tc.allowlist}
			warnings, err := v.ValidateCreate(ctx, v2Gateway("team-a", "gw", tc.url, "ep"))
			require.NoError(t, err)
			if tc.want == nil {
				assert.Empty(t, warnings)
				return
			}
			require.Len(t, warnings, 1)
			for _, s := range tc.want {
				assert.Contains(t, warnings[0], s)
			}
		})
	}
}

// An update that leaves the binding as stored is warned the same way and admitted:
// the warning is not a stricter rule a stored object can fail.
func TestActionsGatewayWebhook_GitHubHostWarningOnUnchangedUpdate(t *testing.T) {
	ctx := context.Background()
	old := settled(v2Gateway("team-a", "gw", ghesURL, "ep"))
	v := &ActionsGatewayCustomValidator{reader: fakeReader(t, fqdnProxy("team-a", "ep"), old)}

	updated := old.DeepCopy()
	updated.Labels = map[string]string{"edited": "yes"}
	warnings, err := v.ValidateUpdate(ctx, old, updated)
	require.NoError(t, err)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], `"ghes.corp.example"`)
}

func TestActionsGatewayWebhook_GitHubHostWarningReadFailureAdmits(t *testing.T) {
	ctx := context.Background()
	old := settled(v2Gateway("team-a", "gw", ghesURL, "ep"))
	v := &ActionsGatewayCustomValidator{reader: proxyUnreadable{fakeReader(t, fqdnProxy("team-a", "ep"), old)}}

	warnings, err := v.ValidateUpdate(ctx, old, old.DeepCopy())
	require.NoError(t, err)
	assert.Empty(t, warnings)

	assert.Empty(t, gitHubHostWarnings(ctx, failingReader{}, nil, "team-a", "ghes.corp.example",
		[]proxyBinding{{ref: &agcv2.ProxyObjectRef{Name: "ep"}, field: "spec.defaultProxyRef"}}))
}

func TestActionsGatewayWebhook_GitHubHostWarningViaRunnerSetProxy(t *testing.T) {
	ctx := context.Background()
	rs := scaleSetRS("rs", "team-a", "gw", "linux")
	rs.Spec.ProxyRef = &agcv2.ProxyObjectRef{Name: "ep"}
	v := &ActionsGatewayCustomValidator{reader: fakeReader(t, fqdnProxy("team-a", "ep"), rs)}

	warnings, err := v.ValidateCreate(ctx, v2Gateway("team-a", "gw", ghesURL, ""))
	require.NoError(t, err)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], `RunnerSet "rs"`)
}

func TestActionsGatewayWebhook_GitHubHostWarningSkipsUngrantedSharedProxy(t *testing.T) {
	ctx := context.Background()
	shared := fqdnProxy("provider", "shared")
	shared.Spec.Sharing = &agcv2.ProxySharing{AllowedNamespaces: []string{"someone-else"}}
	gw := v2Gateway("consumer", "gw", ghesURL, "")
	gw.Spec.DefaultProxyRef = &agcv2.ProxyObjectRef{Name: "shared", Namespace: "provider"}
	v := &ActionsGatewayCustomValidator{reader: fakeReader(t, shared)}

	warnings, err := v.ValidateCreate(ctx, gw)
	require.NoError(t, err)
	assert.Empty(t, warnings)

	shared.Spec.Sharing.AllowedNamespaces = []string{"consumer"}
	v = &ActionsGatewayCustomValidator{reader: fakeReader(t, shared)}
	warnings, err = v.ValidateCreate(ctx, gw)
	require.NoError(t, err)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], `EgressProxy "provider/shared"`)
}

func TestRunnerSetWebhook_GitHubHostWarning(t *testing.T) {
	ctx := context.Background()
	gw := v2Gateway("team-a", "gw", ghesURL, "default-ep")

	t.Run("explicit proxyRef", func(t *testing.T) {
		rs := scaleSetRS("rs", "team-a", "gw", "linux")
		rs.Spec.ProxyRef = &agcv2.ProxyObjectRef{Name: "ep"}
		v := &RunnerSetCustomValidator{reader: fakeReader(t, gw, fqdnProxy("team-a", "ep"))}
		warnings, err := v.ValidateCreate(ctx, rs)
		require.NoError(t, err)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], "spec.proxyRef")
		assert.Contains(t, warnings[0], `"ghes.corp.example"`)
	})
	t.Run("inherits the gateway's defaultProxyRef", func(t *testing.T) {
		v := &RunnerSetCustomValidator{reader: fakeReader(t, gw, fqdnProxy("team-a", "default-ep"))}
		warnings, err := v.ValidateCreate(ctx, scaleSetRS("rs", "team-a", "gw", "linux"))
		require.NoError(t, err)
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0], `ActionsGateway "gw" spec.defaultProxyRef`)
	})
	t.Run("allowlist covers the host", func(t *testing.T) {
		v := &RunnerSetCustomValidator{reader: fakeReader(t, gw, fqdnProxy("team-a", "default-ep")),
			egressAllowlist: allowlist.NewEgressDestination([]string{"ghes.corp.example"}, nil)}
		warnings, err := v.ValidateCreate(ctx, scaleSetRS("rs", "team-a", "gw", "linux"))
		require.NoError(t, err)
		assert.Empty(t, warnings)
	})
	t.Run("ungranted shared proxy", func(t *testing.T) {
		shared := fqdnProxy("provider", "shared")
		shared.Spec.Sharing = &agcv2.ProxySharing{AllowedNamespaces: []string{"someone-else"}}
		rs := scaleSetRS("rs", "team-a", "gw", "linux")
		rs.Spec.ProxyRef = &agcv2.ProxyObjectRef{Name: "shared", Namespace: "provider"}
		v := &RunnerSetCustomValidator{reader: fakeReader(t, gw, shared)}
		warnings, err := v.ValidateCreate(ctx, rs)
		require.NoError(t, err)
		assert.Empty(t, warnings)
	})
	t.Run("missing gateway", func(t *testing.T) {
		v := &RunnerSetCustomValidator{reader: fakeReader(t, fqdnProxy("team-a", "default-ep"))}
		warnings, err := v.ValidateCreate(ctx, scaleSetRS("rs", "team-a", "gw", "linux"))
		require.NoError(t, err)
		assert.Empty(t, warnings)
	})
	t.Run("unchanged update is warned and admitted", func(t *testing.T) {
		old := scaleSetRS("rs", "team-a", "gw", "linux")
		v := &RunnerSetCustomValidator{reader: fakeReader(t, gw, fqdnProxy("team-a", "default-ep"), old)}
		warnings, err := v.ValidateUpdate(ctx, old, old.DeepCopy())
		require.NoError(t, err)
		require.Len(t, warnings, 1)
	})
	t.Run("proxy read failure admits without a warning", func(t *testing.T) {
		old := scaleSetRS("rs", "team-a", "gw", "linux")
		old.Spec.ProxyRef = &agcv2.ProxyObjectRef{Name: "ep"}
		v := &RunnerSetCustomValidator{reader: proxyUnreadable{fakeReader(t, gw, fqdnProxy("team-a", "ep"), old)}}
		warnings, err := v.ValidateUpdate(ctx, old, old.DeepCopy())
		require.NoError(t, err)
		assert.Empty(t, warnings)
	})
}
