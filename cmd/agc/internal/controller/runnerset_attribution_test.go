package controller

import (
	"context"
	"testing"

	"github.com/actions-gateway/github-actions-gateway/api/apinames"
	"github.com/actions-gateway/github-actions-gateway/api/proxyprojection"
	"github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func attributionProjection(ns, proxyNS, proxyName, port string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: apinames.Projection(apinames.ProxyAttribution, proxyNS, proxyName), Namespace: ns},
		Data:       map[string]string{proxyAttributionPortKey: port, proxyprojection.NamespaceKey: proxyNS, proxyprojection.NameKey: proxyName},
	}
}

// A worker moves onto the port the GMC projected for its namespace, from a pool in
// its own namespace and from a shared one alike, and stays on the unattributed
// port when nothing is projected.
func TestResolveRunnerSetRefs_UsesTheProjectedAttributionPort(t *testing.T) {
	const ns, proxyNS = "team-a", "platform-egress"
	share := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: apinames.Projection(apinames.ProxyShare, proxyNS, "shared"), Namespace: ns},
		Data: map[string]string{proxyShareHostKey: "shared-proxy." + proxyNS + ".svc.cluster.local", proxySharePortKey: "8080",
			proxyprojection.NamespaceKey: proxyNS, proxyprojection.NameKey: "shared"},
	}
	local := &v2.EgressProxy{ObjectMeta: metav1.ObjectMeta{Name: "local", Namespace: ns}}

	for _, tc := range []struct {
		name     string
		ref      v2.ProxyObjectRef
		extra    []client.Object
		wantPort int
	}{
		{"own pool, not attributed", v2.ProxyObjectRef{Name: "local"}, nil, 8080},
		{"own pool, attributed", v2.ProxyObjectRef{Name: "local"}, []client.Object{attributionProjection(ns, ns, "local", "8101")}, 8101},
		{"shared pool, not attributed", v2.ProxyObjectRef{Name: "shared", Namespace: proxyNS}, nil, 8080},
		{"shared pool, attributed", v2.ProxyObjectRef{Name: "shared", Namespace: proxyNS}, []client.Object{attributionProjection(ns, proxyNS, "shared", "8102")}, 8102},
		{"another pool's projection", v2.ProxyObjectRef{Name: "local"}, []client.Object{attributionProjection(ns, proxyNS, "shared", "8102")}, 8080},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref := tc.ref
			rs := rsObj("set", ns, func(rs *v2.RunnerSet) { rs.Spec.ProxyRef = &ref })
			objs := append([]client.Object{gwObj("gw", ns, ""), tmplObj("tmpl", ns), share, local, rs}, tc.extra...)
			c := fake.NewClientBuilder().WithScheme(runnerSetTestScheme(t)).WithObjects(objs...).Build()

			refs, res := resolveRunnerSetRefs(context.Background(), c, c, rs)
			require.True(t, res.resolved(), "%+v", res)
			assert.Equal(t, tc.wantPort, refs.proxy.port)
		})
	}
}

func TestResolveRunnerSetRefs_RejectsABadAttributionPort(t *testing.T) {
	for port, want := range map[string]string{"eighty": "unparseable", "8080": "outside", "8133": "outside"} {
		t.Run(port, func(t *testing.T) {
			const ns = "team-a"
			rs := rsObj("set", ns, func(rs *v2.RunnerSet) { rs.Spec.ProxyRef = &v2.ProxyObjectRef{Name: "local"} })
			c := fake.NewClientBuilder().WithScheme(runnerSetTestScheme(t)).WithObjects(
				gwObj("gw", ns, ""), tmplObj("tmpl", ns), rs,
				&v2.EgressProxy{ObjectMeta: metav1.ObjectMeta{Name: "local", Namespace: ns}},
				attributionProjection(ns, ns, "local", port),
			).Build()

			_, res := resolveRunnerSetRefs(context.Background(), c, c, rs)
			require.Error(t, res.err)
			assert.Contains(t, res.err.Error(), want)
		})
	}
}

// ("a-b", "c") and ("a", "b-c") derive one legacy name. A set referencing one pool
// never takes the other's proxy or port from it, and takes its own from its current name.
func TestResolveRunnerSetRefs_CollidingPoolHoldsTheLegacyName(t *testing.T) {
	const ns = "team-a"
	share := func(name, proxyNS, proxyName string) *corev1.ConfigMap {
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Data: map[string]string{proxyShareHostKey: proxyName + "-proxy." + proxyNS + ".svc.cluster.local", proxySharePortKey: "8080",
				proxyprojection.NamespaceKey: proxyNS, proxyprojection.NameKey: proxyName},
		}
	}
	port := func(name, proxyNS, proxyName, port string) *corev1.ConfigMap {
		cm := attributionProjection(ns, proxyNS, proxyName, port)
		cm.Name = name
		return cm
	}
	const legacyShare, legacyPort = "proxy-share-a-b-c", "proxy-attribution-a-b-c"
	mineShare := share("proxy-share.a.b-c", "a", "b-c")
	rs := rsObj("set", ns, func(rs *v2.RunnerSet) { rs.Spec.ProxyRef = &v2.ProxyObjectRef{Name: "b-c", Namespace: "a"} })
	resolve := func(t *testing.T, projected ...client.Object) (*resolvedRefs, refResolution) {
		c := fake.NewClientBuilder().WithScheme(runnerSetTestScheme(t)).
			WithObjects(append([]client.Object{gwObj("gw", ns, ""), tmplObj("tmpl", ns), rs}, projected...)...).Build()
		return resolveRunnerSetRefs(context.Background(), c, c, rs)
	}

	t.Run("no share of its own", func(t *testing.T) {
		_, res := resolve(t, share(legacyShare, "a-b", "c"))
		require.False(t, res.resolved(), "a share naming a-b/c must not resolve a reference to a/b-c")
		assert.Equal(t, v2.ReasonProxyShareNotGranted, res.reason)
	})
	t.Run("its own share under its current name", func(t *testing.T) {
		refs, res := resolve(t, share(legacyShare, "a-b", "c"), mineShare)
		require.True(t, res.resolved(), "%+v", res)
		assert.Equal(t, "b-c-proxy.a.svc.cluster.local", refs.proxy.host)
		assert.Equal(t, mineShare.Name, refs.proxy.caConfigMapName)
	})
	t.Run("no port of its own", func(t *testing.T) {
		refs, res := resolve(t, mineShare, port(legacyPort, "a-b", "c", "8105"))
		require.True(t, res.resolved(), "%+v", res)
		assert.Equal(t, 8080, refs.proxy.port, "a-b/c's attributed port must not move a/b-c's workers")
	})
	t.Run("its own port under its current name", func(t *testing.T) {
		refs, res := resolve(t, mineShare, port(legacyPort, "a-b", "c", "8105"), port("proxy-attribution.a.b-c", "a", "b-c", "8106"))
		require.True(t, res.resolved(), "%+v", res)
		assert.Equal(t, 8106, refs.proxy.port)
	})
}
