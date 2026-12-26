package controller

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	gmcv2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func attributingPool(allowed ...string) *gmcv2.EgressProxy {
	return newEP("shared", "provider", func(ep *gmcv2.EgressProxy) {
		ep.Spec.FailureAttribution = failureAttributionPerConsumerPort
		ep.Spec.Sharing = &gmcv2.ProxySharing{AllowedNamespaces: allowed}
	})
}

// gatewayUsing returns a gateway in ns whose defaultProxyRef names provider/shared,
// opted in when perJob is set.
func gatewayUsing(ns string, perJob bool) *gmcv2.ActionsGateway {
	ag := &gmcv2.ActionsGateway{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "gw"}}
	ag.Spec.DefaultProxyRef = &gmcv2.ProxyObjectRef{Name: "shared"}
	if ns != "provider" {
		ag.Spec.DefaultProxyRef.Namespace = "provider"
	}
	if perJob {
		ag.Spec.ProxyFailureAttribution = proxyFailureAttributionPerJob
	}
	return ag
}

func reconcilePool(t *testing.T, c client.Client) {
	t.Helper()
	reconcilePoolAt(t, c, time.Now())
}

func reconcilePoolAt(t *testing.T, c client.Client, now time.Time) ctrl.Result {
	t.Helper()
	// A refreshed cache, so the never-refreshed recheck does not shorten the
	// requeue these tests assert.
	cache := &IPRangeCache{}
	cache.MarkRefreshed(now)
	r := &EgressProxyReconciler{Client: c, Scheme: c.Scheme(), IPCache: cache, ProxyImage: "proxy:test", Now: func() time.Time { return now }}
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "provider", Name: "shared"}})
	require.NoError(t, err)
	return res
}

func poolEnv(t *testing.T, c client.Client) map[string]string {
	t.Helper()
	var dep appsv1.Deployment
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "provider", Name: "shared-proxy"}, &dep))
	env := map[string]string{}
	for _, e := range dep.Spec.Template.Spec.Containers[0].Env {
		env[e.Name] = e.Value
	}
	return env
}

func TestAllocateAttributionPorts_KeepsHeldPortsAndFillsTheLowestFree(t *testing.T) {
	got := allocateAttributionPorts([]string{"a", "b", "c"}, map[string]int{"b": 8101, "gone": 8100}, nil)
	assert.Equal(t, map[string]int{"a": 8100, "b": 8101, "c": 8102}, got,
		"b keeps 8101 and the freed 8100 goes to the first new namespace")

	got = allocateAttributionPorts([]string{"a", "b"}, map[string]int{"a": 9000, "b": 8100}, nil)
	assert.Equal(t, map[string]int{"a": 8101, "b": 8100}, got, "a port outside the range is reassigned")

	assert.Nil(t, allocateAttributionPorts(nil, map[string]int{"a": 8100}, nil))

	got = allocateAttributionPorts([]string{"a", "c"}, map[string]int{"gone": 8100}, map[string]int{"gone": 8100})
	assert.Equal(t, map[string]int{"a": 8101, "c": 8102}, got, "a held port is not free")

	full := map[string]int{}
	for i := range maxAttributedNamespaces {
		full[fmt.Sprintf("held-%d", i)] = attributionPortBase + i
	}
	assert.Empty(t, allocateAttributionPorts([]string{"a"}, nil, full), "no port outside the range")
}

func TestAttributionPortsEnv_RoundTripsThroughTheDeployment(t *testing.T) {
	ports := map[string]int{"team-b": 8101, "team-a": 8100}
	assert.Equal(t, "team-a=8100,team-b=8101", attributionPortsEnv(ports))

	dep := &appsv1.Deployment{}
	dep.Spec.Template.Spec.Containers = []corev1.Container{{
		Name: proxyContainerName,
		Env:  []corev1.EnvVar{{Name: "PROXY_ATTRIBUTION_PORTS", Value: attributionPortsEnv(ports)}},
	}}
	assert.Equal(t, ports, liveAttributionPorts(dep))
	assert.Empty(t, liveAttributionPorts(&appsv1.Deployment{}))
}

func TestAttributedNamespacesFor_NeedsOptInReferenceAndGrant(t *testing.T) {
	other := gatewayUsing("team-e", true)
	other.Spec.DefaultProxyRef.Name = "another-pool"
	rsOnly := &gmcv2.RunnerSet{ObjectMeta: metav1.ObjectMeta{Namespace: "team-f", Name: "rs"}}
	rsOnly.Spec.ProxyRef = &gmcv2.ProxyObjectRef{Namespace: "provider", Name: "shared"}
	optInNoRef := &gmcv2.ActionsGateway{ObjectMeta: metav1.ObjectMeta{Namespace: "team-f", Name: "gw"}}
	optInNoRef.Spec.ProxyFailureAttribution = proxyFailureAttributionPerJob

	ep := attributingPool("team-a", "team-b", "team-e", "team-f")
	c := fake.NewClientBuilder().WithScheme(egressProxyTestScheme(t)).WithObjects(
		gatewayUsing("provider", true), // the pool's own namespace, no grant needed
		gatewayUsing("team-a", true),   // granted and opted in
		gatewayUsing("team-b", false),  // granted, not opted in
		gatewayUsing("team-d", true),   // opted in, not granted
		other,                          // opted in and granted, names another pool
		rsOnly, optInNoRef,             // referenced by a RunnerSet, opted in by a gateway that names no pool
	).Build()

	got, err := attributedNamespacesFor(context.Background(), c, ep)
	require.NoError(t, err)
	assert.Equal(t, []string{"provider", "team-a", "team-f"}, got)

	ep.Spec.FailureAttribution = "Disabled"
	got, err = attributedNamespacesFor(context.Background(), c, ep)
	require.NoError(t, err)
	assert.Empty(t, got, "a pool that has not opted in attributes nothing")
}

// Off must be off at the pool: an upgraded GMC rolls no pool whose spec did not
// opt in, so the children it builds are exactly the ones it built before.
func TestEgressProxyReconcile_UnattributedPoolIsUnchanged(t *testing.T) {
	for name, ep := range map[string]*gmcv2.EgressProxy{
		"pool disabled": newEP("shared", "provider", func(ep *gmcv2.EgressProxy) {
			ep.Spec.Sharing = &gmcv2.ProxySharing{AllowedNamespaces: []string{"team-a"}}
		}),
		"pool on, no namespace opted in": attributingPool("team-a"),
	} {
		t.Run(name, func(t *testing.T) {
			c := withGMCSecretVerbs(fake.NewClientBuilder().WithScheme(egressProxyTestScheme(t)).
				WithObjects(ep, gatewayUsing("team-a", name == "pool disabled")).WithStatusSubresource(ep).Build())
			reconcilePool(t, c)
			ctx := context.Background()

			var dep appsv1.Deployment
			require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "provider", Name: "shared-proxy"}, &dep))
			want := unattributedProxyDeployment(ep)
			assert.Equal(t, want.Spec.Template, dep.Spec.Template)

			var svc corev1.Service
			require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "provider", Name: "shared-proxy"}, &svc))
			assert.Equal(t, buildEgressProxyService(ep).Spec.Ports, svc.Spec.Ports)

			for _, key := range []types.NamespacedName{
				{Namespace: "provider", Name: "shared-proxy-attr"},
			} {
				assert.True(t, apierrors.IsNotFound(c.Get(ctx, key, &corev1.Service{})), "%s must not exist", key)
			}
			for _, name := range []string{"shared-attribution-tls", "shared-attribution-clients"} {
				assert.True(t, apierrors.IsNotFound(c.Get(ctx, types.NamespacedName{Namespace: "provider", Name: name}, &corev1.Secret{})), "%s must not exist", name)
			}
		})
	}
}

func TestEgressProxyReconcile_GivesEachOptedInNamespaceItsOwnPort(t *testing.T) {
	ep := attributingPool("team-a", "team-b")
	c := fake.NewClientBuilder().WithScheme(egressProxyTestScheme(t)).WithObjects(
		ep, gatewayUsing("provider", true), gatewayUsing("team-a", true), gatewayUsing("team-b", false),
	).WithStatusSubresource(ep).Build()
	reconcilePool(t, c)
	ctx := context.Background()

	env := poolEnv(t, c)
	assert.Equal(t, "provider=8100,team-a=8101", env["PROXY_ATTRIBUTION_PORTS"])
	assert.Equal(t, "8444", env["PROXY_ATTRIBUTION_PORT"])
	assert.NotEmpty(t, env["PROXY_ATTRIBUTION_CLIENT_CA_FILE"])

	var svc corev1.Service
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "provider", Name: "shared-proxy"}, &svc))
	targets := map[string]int32{}
	for _, p := range svc.Spec.Ports {
		targets[p.Name] = p.TargetPort.IntVal
	}
	assert.Equal(t, int32(8100), targets["attr-8100"])
	assert.Equal(t, int32(8101), targets["attr-8101"])

	var headless corev1.Service
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "provider", Name: "shared-proxy-attr"}, &headless))
	assert.Equal(t, corev1.ClusterIPNone, headless.Spec.ClusterIP)

	// team-a's workers on 8101 only, and its AGC on the read port, each as one peer
	// so the namespace and pod selectors AND.
	var np networkingv1.NetworkPolicy
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "provider", Name: "shared-proxy"}, &np))
	rulesFor := func(ns string) map[int32]metav1.LabelSelector {
		out := map[int32]metav1.LabelSelector{}
		for _, rule := range np.Spec.Ingress {
			for _, peer := range rule.From {
				if peer.NamespaceSelector != nil && peer.NamespaceSelector.MatchLabels[corev1.LabelMetadataName] == ns {
					require.Len(t, rule.From, 1)
					require.NotNil(t, peer.PodSelector)
					out[rule.Ports[0].Port.IntVal] = *peer.PodSelector
				}
			}
		}
		return out
	}
	teamA := rulesFor("team-a")
	assert.Equal(t, map[string]string{labelComponent: componentWorkload}, teamA[8101].MatchLabels)
	assert.Equal(t, agcAppName, teamA[attributionReadPort].MatchLabels["app.kubernetes.io/name"])
	assert.Len(t, teamA, 3, "the sharing rule on 8080, its own port, and the read port")
	assert.Empty(t, rulesFor("team-b")[8100], "a namespace that did not opt in is admitted on no attributed port")

	// One client cert per attributed namespace, naming it and chaining to the CA
	// the pool verifies against; the server cert covers the Service name.
	var server, clients corev1.Secret
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "provider", Name: "shared-attribution-tls"}, &server))
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "provider", Name: "shared-attribution-clients"}, &clients))
	assert.Equal(t, []string{"provider", "team-a"}, attributionClientNamespaces(&clients))
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(server.Data[metricsCACertKey]))
	for _, ns := range []string{"provider", "team-a"} {
		cert, err := parseCertPEM(clients.Data[attributionClientCertKey(ns)])
		require.NoError(t, err)
		assert.Equal(t, ns, cert.Subject.CommonName)
		_, err = cert.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
		assert.NoError(t, err, "%s's client cert must chain to the pool's attribution CA", ns)
	}
	serverCert, err := parseCertPEM(server.Data[corev1.TLSCertKey])
	require.NoError(t, err)
	_, err = serverCert.Verify(x509.VerifyOptions{Roots: roots, DNSName: "shared-proxy.provider.svc"})
	assert.NoError(t, err)
}

// A grant change moves no namespace that keeps its port, and the bundle is
// reissued only when the namespace set changes, rolling the pool through the CA
// hash on its pod template.
func TestEgressProxyReconcile_PortsAndBundleAreStableAcrossGrantChanges(t *testing.T) {
	ep := attributingPool("team-a", "team-b")
	own := gatewayUsing("provider", true)
	teamB := gatewayUsing("team-b", false)
	c := withGMCSecretVerbs(fake.NewClientBuilder().WithScheme(egressProxyTestScheme(t)).WithObjects(
		ep, own, gatewayUsing("team-a", true), teamB,
	).WithStatusSubresource(ep).Build())
	ctx := context.Background()
	caHash := func() string {
		var dep appsv1.Deployment
		require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "provider", Name: "shared-proxy"}, &dep))
		return dep.Spec.Template.Annotations[annAttributionCA]
	}

	reconcilePool(t, c)
	first := caHash()
	require.NotEmpty(t, first)
	reconcilePool(t, c)
	assert.Equal(t, "provider=8100,team-a=8101", poolEnv(t, c)["PROXY_ATTRIBUTION_PORTS"])
	assert.Equal(t, first, caHash(), "an unchanged namespace set keeps the bundle")

	own.Spec.ProxyFailureAttribution = ""
	require.NoError(t, c.Update(ctx, own))
	reconcilePool(t, c)
	assert.Equal(t, "team-a=8101", poolEnv(t, c)["PROXY_ATTRIBUTION_PORTS"], "team-a keeps its port")
	second := caHash()
	assert.NotEqual(t, first, second, "a namespace leaving reissues the bundle")

	teamB.Spec.ProxyFailureAttribution = proxyFailureAttributionPerJob
	require.NoError(t, c.Update(ctx, teamB))
	reconcilePool(t, c)
	assert.Equal(t, "team-a=8101,team-b=8100", poolEnv(t, c)["PROXY_ATTRIBUTION_PORTS"], "the freed port is reused")
	assert.NotEqual(t, second, caHash())
}

// A consumer namespace named "ca" must not land on the clients Secret's own CA key:
// the CA stays the pool's, the namespace set reads back whole, and an unchanged set
// keeps the bundle rather than reissuing it every reconcile.
func TestEgressProxyReconcile_NamespaceNamedCAKeepsTheBundle(t *testing.T) {
	ep := attributingPool("ca", "team-b")
	c := withGMCSecretVerbs(fake.NewClientBuilder().WithScheme(egressProxyTestScheme(t)).WithObjects(
		ep, gatewayUsing("ca", true), gatewayUsing("team-b", true),
	).WithStatusSubresource(ep).Build())
	ctx := context.Background()
	caHash := func() string {
		var dep appsv1.Deployment
		require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "provider", Name: "shared-proxy"}, &dep))
		return dep.Spec.Template.Annotations[annAttributionCA]
	}

	reconcilePool(t, c)
	first := caHash()
	require.NotEmpty(t, first)

	var server, clients corev1.Secret
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "provider", Name: "shared-attribution-tls"}, &server))
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "provider", Name: "shared-attribution-clients"}, &clients))
	assert.Equal(t, string(server.Data[metricsCACertKey]), string(clients.Data[metricsCACertKey]),
		"the clients Secret's CA must be the pool's CA, not the ca namespace's client cert")
	assert.Equal(t, []string{"ca", "team-b"}, attributionClientNamespaces(&clients))
	cert, err := parseCertPEM(clients.Data[attributionClientCertKey("ca")])
	require.NoError(t, err)
	assert.Equal(t, "ca", cert.Subject.CommonName)

	reconcilePool(t, c)
	assert.Equal(t, first, caHash(), "an unchanged namespace set keeps the bundle")
}

// The GMC's role grants no delete on Secrets, so a reconcile that deletes one is
// refused 403 on a real cluster. The fake client and envtest run as admin, so the
// refusal is injected here.
// withGMCSecretVerbs refuses what the GMC's shipped RBAC refuses on Secrets: any
// delete, any patch, and any list, since its reads are bound per tenant namespace
// and the fake client runs as admin.
func withGMCSecretVerbs(base client.WithWatch) client.WithWatch {
	return interceptor.NewClient(base, interceptor.Funcs{
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if _, ok := obj.(*corev1.Secret); ok {
				return apierrors.NewForbidden(corev1.Resource("secrets"), obj.GetName(), nil)
			}
			return cl.Delete(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*corev1.Secret); ok {
				return apierrors.NewForbidden(corev1.Resource("secrets"), obj.GetName(), nil)
			}
			return cl.Patch(ctx, obj, patch, opts...)
		},
		List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*corev1.SecretList); ok {
				return apierrors.NewForbidden(corev1.Resource("secrets"), "", nil)
			}
			return cl.List(ctx, list, opts...)
		},
	})
}

func TestEgressProxyReconcile_NeverDeletesSecrets(t *testing.T) {
	ep := attributingPool("team-a")
	teamA := gatewayUsing("team-a", true)
	c := withGMCSecretVerbs(fake.NewClientBuilder().WithScheme(egressProxyTestScheme(t)).
		WithObjects(ep, teamA).WithStatusSubresource(ep).Build())
	ctx := context.Background()

	reconcilePool(t, c)
	require.Equal(t, "team-a=8100", poolEnv(t, c)["PROXY_ATTRIBUTION_PORTS"])

	teamA.Spec.ProxyFailureAttribution = ""
	require.NoError(t, c.Update(ctx, teamA))
	reconcilePool(t, c) // a pool that stops attributing
	reconcilePool(t, c) // and one that never did, in steady state
	assert.Empty(t, poolEnv(t, c)["PROXY_ATTRIBUTION_PORTS"])
	for _, name := range []string{"shared-attribution-tls", "shared-attribution-clients"} {
		var s corev1.Secret
		require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "provider", Name: name}, &s))
		for k, v := range s.Data {
			assert.Empty(t, v, "%s[%s] must hold no key material once nothing is attributed", name, k)
		}
	}
	assert.True(t, apierrors.IsNotFound(c.Get(ctx, types.NamespacedName{Namespace: "provider", Name: "shared-proxy-attr"}, &corev1.Service{})))
}

// The daily IP-range refresh replaces the pool policy's ingress wholesale, so it
// must rebuild the attributed ports' rules rather than drop them until the next
// pool reconcile.
func TestIPRangeRefresh_KeepsAttributionIngress(t *testing.T) {
	ep := attributingPool("team-a")
	c := fake.NewClientBuilder().WithScheme(egressProxyTestScheme(t)).
		WithObjects(ep, gatewayUsing("team-a", true)).WithStatusSubresource(ep).Build()
	reconcilePool(t, c)
	ctx := context.Background()

	_, cidr, err := net.ParseCIDR("140.82.112.0/20")
	require.NoError(t, err)
	r := &IPRangeReconciler{Client: c}
	require.NoError(t, r.patchEgressProxyNetworkPolicy(ctx, ep, []net.IPNet{*cidr}))

	var np networkingv1.NetworkPolicy
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "provider", Name: "shared-proxy"}, &np))
	var ports []int32
	for _, rule := range np.Spec.Ingress {
		for _, peer := range rule.From {
			if peer.NamespaceSelector != nil && peer.NamespaceSelector.MatchLabels[corev1.LabelMetadataName] == "team-a" {
				ports = append(ports, rule.Ports[0].Port.IntVal)
			}
		}
	}
	assert.ElementsMatch(t, []int32{proxyPort, 8100, attributionReadPort}, ports)

	// A held port keeps its workload rule through the refresh, and loses the read rule.
	var dep appsv1.Deployment
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "provider", Name: "shared-proxy"}, &dep))
	metav1.SetMetaDataAnnotation(&dep.ObjectMeta, annAttributionHeld, "team-a="+time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	require.NoError(t, c.Update(ctx, &dep))
	require.NoError(t, r.patchEgressProxyNetworkPolicy(ctx, ep, []net.IPNet{*cidr}))
	assert.ElementsMatch(t, []int32{proxyPort, 8100}, ingressPortsFor(t, c, "team-a"))
}

// ingressPortsFor lists the ports the pool's NetworkPolicy admits ns on.
func ingressPortsFor(t *testing.T, c client.Client, ns string) []int32 {
	t.Helper()
	var np networkingv1.NetworkPolicy
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "provider", Name: "shared-proxy"}, &np))
	var ports []int32
	for _, rule := range np.Spec.Ingress {
		for _, peer := range rule.From {
			if peer.NamespaceSelector != nil && peer.NamespaceSelector.MatchLabels[corev1.LabelMetadataName] == ns {
				ports = append(ports, rule.Ports[0].Port.IntVal)
			}
		}
	}
	return ports
}

func runnerSetIn(ns string, lifetime *metav1.Duration) *gmcv2.RunnerSet {
	rs := &gmcv2.RunnerSet{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "rs"}}
	rs.Spec.GatewayRef.Name = "gw"
	rs.Spec.MaxWorkerLifetime = lifetime
	return rs
}

// A namespace that opts out while it may still have workers on its port keeps the
// port, listening and admitted, for its longest worker lifetime, and nobody else
// is given it meanwhile. New jobs move off it at once.
func TestEgressProxyReconcile_HoldsADepartingNamespacesPortForItsWorkers(t *testing.T) {
	ep := attributingPool("team-a", "team-b")
	teamA := gatewayUsing("team-a", true)
	teamB := gatewayUsing("team-b", false)
	dep := &appsv1.Deployment{}
	c := fake.NewClientBuilder().WithScheme(egressProxyTestScheme(t)).WithObjects(
		ep, teamA, teamB, runnerSetIn("team-a", &metav1.Duration{Duration: 2 * time.Hour}),
	).WithStatusSubresource(ep, dep).Build()
	ctx := context.Background()
	key := types.NamespacedName{Namespace: "team-a", Name: proxyAttributionName("provider", "shared")}
	start := time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)
	caHash := func() string {
		var d appsv1.Deployment
		require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "provider", Name: "shared-proxy"}, &d))
		return d.Spec.Template.Annotations[annAttributionCA]
	}

	reconcilePoolAt(t, c, start)
	markRolledOut(t, c)
	reconcilePoolAt(t, c, start)
	require.NoError(t, c.Get(ctx, key, &corev1.ConfigMap{}))
	before := caHash()

	teamA.Spec.ProxyFailureAttribution = ""
	require.NoError(t, c.Update(ctx, teamA))
	res := reconcilePoolAt(t, c, start)
	assert.True(t, apierrors.IsNotFound(c.Get(ctx, key, &corev1.ConfigMap{})), "new jobs move off the port at once")
	assert.Equal(t, "team-a=8100", poolEnv(t, c)["PROXY_ATTRIBUTION_PORTS"], "the listener stays for running workers")
	assert.ElementsMatch(t, []int32{proxyPort, 8100}, ingressPortsFor(t, c, "team-a"), "admitted on its port, not on the read port")
	assert.Equal(t, before, caHash(), "a departure rolls nothing")
	assert.Equal(t, 2*time.Hour, res.RequeueAfter, "the release is reconciled on time")

	teamB.Spec.ProxyFailureAttribution = proxyFailureAttributionPerJob
	require.NoError(t, c.Update(ctx, teamB))
	reconcilePoolAt(t, c, start.Add(time.Hour))
	assert.Equal(t, "team-a=8100,team-b=8101", poolEnv(t, c)["PROXY_ATTRIBUTION_PORTS"], "a joiner is not given a held port")

	reconcilePoolAt(t, c, start.Add(2*time.Hour))
	assert.Equal(t, "team-b=8101", poolEnv(t, c)["PROXY_ATTRIBUTION_PORTS"], "the hold ends with the longest worker lifetime")
	assert.Empty(t, ingressPortsFor(t, c, "team-a")[1:], "only the sharing rule on 8080 is left")
	var d appsv1.Deployment
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "provider", Name: "shared-proxy"}, &d))
	assert.NotContains(t, d.Annotations, annAttributionHeld)
}

// A namespace that opts back in during its hold takes its own port back.
func TestEgressProxyReconcile_RejoiningDuringAHoldKeepsThePort(t *testing.T) {
	ep := attributingPool("team-a", "team-b")
	teamA := gatewayUsing("team-a", true)
	dep := &appsv1.Deployment{}
	c := fake.NewClientBuilder().WithScheme(egressProxyTestScheme(t)).WithObjects(
		ep, teamA, gatewayUsing("team-b", true), runnerSetIn("team-a", nil),
	).WithStatusSubresource(ep, dep).Build()
	ctx := context.Background()
	start := time.Now()

	reconcilePoolAt(t, c, start)
	teamA.Spec.ProxyFailureAttribution = ""
	require.NoError(t, c.Update(ctx, teamA))
	reconcilePoolAt(t, c, start)
	var d appsv1.Deployment
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "provider", Name: "shared-proxy"}, &d))
	assert.Equal(t, start.Add(defaultWorkerLifetime).UTC().Format(time.RFC3339), liveAttributionHolds(&d)["team-a"].Format(time.RFC3339),
		"an uncapped RunnerSet is held for the default worker lifetime")

	teamA.Spec.ProxyFailureAttribution = proxyFailureAttributionPerJob
	require.NoError(t, c.Update(ctx, teamA))
	reconcilePoolAt(t, c, start.Add(time.Minute))
	markRolledOut(t, c)
	reconcilePoolAt(t, c, start.Add(time.Minute))
	assert.Equal(t, "team-a=8100,team-b=8101", poolEnv(t, c)["PROXY_ATTRIBUTION_PORTS"])
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "provider", Name: "shared-proxy"}, &d))
	assert.NotContains(t, d.Annotations, annAttributionHeld)
	var cm corev1.ConfigMap
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: proxyAttributionName("provider", "shared")}, &cm))
	assert.Equal(t, "8100", cm.Data[attributionProxyPortKey])
}

// Turning attribution off at the pool holds every port the same way; withdrawing a
// grant holds none, since the namespace is then refused on every port.
func TestEgressProxyReconcile_HoldsOnPoolOptOutButNotOnRevokedGrant(t *testing.T) {
	ep := attributingPool("team-a", "team-b")
	dep := &appsv1.Deployment{}
	c := fake.NewClientBuilder().WithScheme(egressProxyTestScheme(t)).WithObjects(
		ep, gatewayUsing("team-a", true), gatewayUsing("team-b", true),
		runnerSetIn("team-a", nil), runnerSetIn("team-b", nil),
	).WithStatusSubresource(ep, dep).Build()
	ctx := context.Background()
	start := time.Now()

	reconcilePoolAt(t, c, start)
	require.Equal(t, "team-a=8100,team-b=8101", poolEnv(t, c)["PROXY_ATTRIBUTION_PORTS"])

	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ep), ep))
	ep.Spec.Sharing.AllowedNamespaces = []string{"team-b"}
	require.NoError(t, c.Update(ctx, ep))
	reconcilePoolAt(t, c, start)
	assert.Equal(t, "team-b=8101", poolEnv(t, c)["PROXY_ATTRIBUTION_PORTS"], "a revoked grant is not held")

	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ep), ep))
	ep.Spec.FailureAttribution = ""
	require.NoError(t, c.Update(ctx, ep))
	reconcilePoolAt(t, c, start)
	assert.Equal(t, "team-b=8101", poolEnv(t, c)["PROXY_ATTRIBUTION_PORTS"], "the pool keeps serving the held port")

	reconcilePoolAt(t, c, start.Add(defaultWorkerLifetime))
	var d appsv1.Deployment
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "provider", Name: "shared-proxy"}, &d))
	assert.Equal(t, unattributedProxyDeployment(ep).Spec.Template, d.Spec.Template,
		"once the hold ends the pool is back to its unattributed template")
}

// unattributedProxyDeployment is what the reconciler builds for a pool with no
// attribution: the builder's Deployment plus the default worker separation term.
func unattributedProxyDeployment(ep *gmcv2.EgressProxy) *appsv1.Deployment {
	dep := buildEgressProxyDeployment(ep, "proxy:test", nil)
	applyWorkerSeparation(&dep.Spec.Template.Spec, WorkerSeparationRequired)
	return dep
}

// The consumer's egress to the range outlives its opt-out while a pool still
// lists it, and it re-reads the pool once the hold ends.
func TestAttributionEgress_FollowsThePoolsPortMap(t *testing.T) {
	ep := attributingPool("team-a")
	teamA := gatewayUsing("team-a", true)
	dep := &appsv1.Deployment{}
	c := fake.NewClientBuilder().WithScheme(egressProxyTestScheme(t)).WithObjects(
		ep, teamA, runnerSetIn("team-a", &metav1.Duration{Duration: time.Hour}),
	).WithStatusSubresource(ep, dep).Build()
	ctx := context.Background()
	shared := []remoteProxy{{Namespace: "provider", Name: "shared"}}
	start := time.Now().Truncate(time.Second) // the hold is recorded to the second

	need, wait, err := attributionEgress(ctx, c, "team-a", shared, start)
	require.NoError(t, err)
	assert.True(t, need, "opted in, before the pool has a port for it")
	assert.Zero(t, wait)

	reconcilePoolAt(t, c, start)
	teamA.Spec.ProxyFailureAttribution = ""
	require.NoError(t, c.Update(ctx, teamA))
	need, _, err = attributionEgress(ctx, c, "team-a", shared, start)
	require.NoError(t, err)
	assert.True(t, need, "opted out, but the pool still lists it before its own reconcile")

	reconcilePoolAt(t, c, start)
	need, wait, err = attributionEgress(ctx, c, "team-a", shared, start)
	require.NoError(t, err)
	assert.True(t, need, "the pool holds its port")
	assert.Equal(t, time.Hour+attributionReleaseSlack, wait)

	reconcilePoolAt(t, c, start.Add(time.Hour))
	need, wait, err = attributionEgress(ctx, c, "team-a", shared, start.Add(time.Hour))
	require.NoError(t, err)
	assert.False(t, need, "released")
	assert.Zero(t, wait)
}

// markRolledOut sets the pool Deployment's status as a finished rollout would.
func markRolledOut(t *testing.T, c client.Client) {
	t.Helper()
	ctx := context.Background()
	var dep appsv1.Deployment
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "provider", Name: "shared-proxy"}, &dep))
	n := *dep.Spec.Replicas
	dep.Status = appsv1.DeploymentStatus{ObservedGeneration: dep.Generation, Replicas: n, UpdatedReplicas: n, AvailableReplicas: n, ReadyReplicas: n}
	require.NoError(t, c.Status().Update(ctx, &dep))
}

// A namespace is pointed at its port only once every replica listens on it, and
// pointed away as soon as it leaves.
func TestEgressProxyReconcile_ProjectsTheConsumerAfterTheRollout(t *testing.T) {
	ep := attributingPool("team-a")
	teamA := gatewayUsing("team-a", true)
	dep := &appsv1.Deployment{}
	c := withGMCSecretVerbs(fake.NewClientBuilder().WithScheme(egressProxyTestScheme(t)).
		WithObjects(ep, teamA).WithStatusSubresource(ep, dep).Build())
	ctx := context.Background()
	key := types.NamespacedName{Namespace: "team-a", Name: proxyAttributionName("provider", "shared")}

	reconcilePool(t, c)
	reconcilePool(t, c)
	assert.True(t, apierrors.IsNotFound(c.Get(ctx, key, &corev1.ConfigMap{})),
		"no replica has rolled onto the port yet, so team-a must not be moved to it")

	markRolledOut(t, c)
	reconcilePool(t, c)
	var cm corev1.ConfigMap
	require.NoError(t, c.Get(ctx, key, &cm))
	assert.Equal(t, "8100", cm.Data[attributionProxyPortKey])
	assert.Equal(t, "shared-proxy-attr.provider.svc.cluster.local", cm.Data[attributionReadHostKey])
	assert.Equal(t, "shared-proxy.provider.svc", cm.Data[attributionServerNameKey])
	var sec corev1.Secret
	require.NoError(t, c.Get(ctx, key, &sec))
	cert, err := parseCertPEM(sec.Data[corev1.TLSCertKey])
	require.NoError(t, err)
	assert.Equal(t, "team-a", cert.Subject.CommonName, "the projected certificate names its own namespace")
	assert.NotEmpty(t, sec.Data[corev1.TLSPrivateKeyKey])

	legacyKey := types.NamespacedName{Namespace: "team-a", Name: "proxy-attribution-provider-shared"}
	var legacyCM corev1.ConfigMap
	var legacySec corev1.Secret
	require.NoError(t, c.Get(ctx, legacyKey, &legacyCM), "an AGC of the release before reads this name alone")
	require.NoError(t, c.Get(ctx, legacyKey, &legacySec))
	assert.Equal(t, "8100", legacyCM.Data[attributionProxyPortKey])
	assert.Equal(t, sec.Data, legacySec.Data)

	teamA.Spec.ProxyFailureAttribution = ""
	require.NoError(t, c.Update(ctx, teamA))
	reconcilePool(t, c)
	for _, key := range []types.NamespacedName{key, legacyKey} {
		assert.True(t, apierrors.IsNotFound(c.Get(ctx, key, &corev1.ConfigMap{})), "%s: a namespace that leaves is moved off at once", key.Name)
		require.NoError(t, c.Get(ctx, key, &sec))
		assert.Empty(t, sec.Data[corev1.TLSPrivateKeyKey], "%s: its client key is blanked, since the GMC cannot delete Secrets", key.Name)
	}
}

// ("prov-ider", "shared") derives the legacy name of ("prov", "ider-shared"). A pool that
// withdrew leaves its blanked Secret there, still labelled its own, and the pool that
// takes the name's ConfigMap must take the Secret with it: its AGC reads the pair.
func TestEgressProxyReconcile_LegacySecretFollowsItsConfigMap(t *testing.T) {
	const legacyName = "proxy-attribution-prov-ider-shared"
	departed := attributingPool("team-a")
	departed.Namespace = "prov-ider"
	pool := attributingPool("team-a")
	pool.Namespace, pool.Name = "prov", "ider-shared"
	gw := gatewayUsing("team-a", true)
	gw.Spec.DefaultProxyRef = &gmcv2.ProxyObjectRef{Namespace: "prov", Name: "ider-shared"}
	leftover := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: legacyName, Labels: attributionProjectionLabels(departed)},
		Data:       map[string][]byte{corev1.TLSCertKey: {}, corev1.TLSPrivateKeyKey: {}},
	}
	c := withGMCSecretVerbs(fake.NewClientBuilder().WithScheme(egressProxyTestScheme(t)).
		WithObjects(departed, pool, gw, leftover).WithStatusSubresource(pool, &appsv1.Deployment{}).Build())
	ctx := context.Background()
	r := &EgressProxyReconciler{Client: c, Scheme: c.Scheme(), IPCache: &IPRangeCache{}, ProxyImage: "proxy:test"}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(pool)}

	_, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	var dep appsv1.Deployment
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "prov", Name: "ider-shared-proxy"}, &dep))
	n := *dep.Spec.Replicas
	dep.Status = appsv1.DeploymentStatus{ObservedGeneration: dep.Generation, Replicas: n, UpdatedReplicas: n, AvailableReplicas: n, ReadyReplicas: n}
	require.NoError(t, c.Status().Update(ctx, &dep))
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)

	var cm corev1.ConfigMap
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: legacyName}, &cm))
	require.Equal(t, "prov", cm.Data[shareProxyNSKey])
	var sec corev1.Secret
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(leftover), &sec))
	assert.NotEmpty(t, sec.Data[corev1.TLSPrivateKeyKey], "the pool holds the ConfigMap, so its AGC reads its certificate here")
	assert.Equal(t, "prov", sec.Labels[labelShareProxyNS])
}

// An AGC reads the legacy pair first, so a quota that refuses the current ConfigMap must
// not leave it holding a port without a certificate.
func TestEgressProxyReconcile_RefusedCurrentConfigMapStillWritesTheLegacyPair(t *testing.T) {
	ep := attributingPool("team-a")
	current := types.NamespacedName{Namespace: "team-a", Name: proxyAttributionName("provider", "shared")}
	base := withGMCSecretVerbs(fake.NewClientBuilder().WithScheme(egressProxyTestScheme(t)).
		WithObjects(ep, gatewayUsing("team-a", true)).WithStatusSubresource(ep, &appsv1.Deployment{}).Build())
	c := interceptor.NewClient(base, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*corev1.ConfigMap); ok && client.ObjectKeyFromObject(obj) == current {
				return apierrors.NewForbidden(corev1.Resource("configmaps"), obj.GetName(), errors.New("exceeded quota"))
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	ctx := context.Background()

	reconcilePool(t, c)
	markRolledOut(t, c)
	r := &EgressProxyReconciler{Client: c, Scheme: c.Scheme(), IPCache: &IPRangeCache{}, ProxyImage: "proxy:test"}
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ep)})
	require.ErrorContains(t, err, "exceeded quota")

	legacy := types.NamespacedName{Namespace: "team-a", Name: "proxy-attribution-provider-shared"}
	require.NoError(t, c.Get(ctx, legacy, &corev1.ConfigMap{}))
	var sec corev1.Secret
	require.NoError(t, c.Get(ctx, legacy, &sec))
	assert.NotEmpty(t, sec.Data[corev1.TLSPrivateKeyKey])
	assert.True(t, apierrors.IsNotFound(c.Get(ctx, current, &corev1.Secret{})), "no ConfigMap points at the current Secret")

	var got gmcv2.EgressProxy
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ep), &got))
	degraded := meta.FindStatusCondition(got.Status.Conditions, gmcv2.ConditionDegraded)
	require.NotNil(t, degraded)
	assert.Equal(t, metav1.ConditionTrue, degraded.Status)
	assert.Contains(t, degraded.Message, "team-a")
}

// A pool whose Deployment is recreated without attribution has no port map left
// to diff against, and must still withdraw what it projected.
func TestEgressProxyReconcile_WithdrawsAfterTheDeploymentForgetsItsPorts(t *testing.T) {
	ep := attributingPool("team-a")
	dep := &appsv1.Deployment{}
	c := withGMCSecretVerbs(fake.NewClientBuilder().WithScheme(egressProxyTestScheme(t)).
		WithObjects(ep, gatewayUsing("team-a", true)).WithStatusSubresource(ep, dep).Build())
	ctx := context.Background()
	key := types.NamespacedName{Namespace: "team-a", Name: proxyAttributionName("provider", "shared")}

	reconcilePool(t, c)
	markRolledOut(t, c)
	reconcilePool(t, c)
	require.NoError(t, c.Get(ctx, key, &corev1.ConfigMap{}))

	require.NoError(t, c.Delete(ctx, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "provider", Name: "shared-proxy"}}))
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ep), ep))
	ep.Spec.FailureAttribution = ""
	require.NoError(t, c.Update(ctx, ep))
	reconcilePool(t, c)
	reconcilePool(t, c)

	assert.True(t, apierrors.IsNotFound(c.Get(ctx, key, &corev1.ConfigMap{})), "team-a must not stay on a port nothing serves")
	var sec corev1.Secret
	require.NoError(t, c.Get(ctx, key, &sec))
	assert.Zero(t, len(sec.Data[corev1.TLSPrivateKeyKey]), "its client key is blanked")
}

// A withdrawal whose blank fails keeps the ConfigMap, which is what finds the
// namespace again, so the next reconcile blanks the key and then withdraws.
func TestEgressProxyReconcile_RetriesAFailedBlankBeforeWithdrawing(t *testing.T) {
	ep := attributingPool("team-a")
	teamA := gatewayUsing("team-a", true)
	dep := &appsv1.Deployment{}
	failBlank := true
	c := interceptor.NewClient(withGMCSecretVerbs(fake.NewClientBuilder().WithScheme(egressProxyTestScheme(t)).
		WithObjects(ep, teamA).WithStatusSubresource(ep, dep).Build()), interceptor.Funcs{
		Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if s, ok := obj.(*corev1.Secret); ok && failBlank && s.Namespace == "team-a" && len(s.Data[corev1.TLSPrivateKeyKey]) == 0 {
				return apierrors.NewServiceUnavailable("transient")
			}
			return cl.Update(ctx, obj, opts...)
		},
	})
	ctx := context.Background()
	key := types.NamespacedName{Namespace: "team-a", Name: proxyAttributionName("provider", "shared")}
	r := &EgressProxyReconciler{Client: c, Scheme: c.Scheme(), IPCache: &IPRangeCache{}, ProxyImage: "proxy:test"}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "provider", Name: "shared"}}

	_, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	markRolledOut(t, c)
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, c.Get(ctx, key, &corev1.ConfigMap{}))

	teamA.Spec.ProxyFailureAttribution = ""
	require.NoError(t, c.Update(ctx, teamA))
	_, _ = r.Reconcile(ctx, req)
	require.NoError(t, c.Get(ctx, key, &corev1.ConfigMap{}), "a failed blank leaves the ConfigMap to find the namespace by")

	failBlank = false
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.True(t, apierrors.IsNotFound(c.Get(ctx, key, &corev1.ConfigMap{})))
	var sec corev1.Secret
	require.NoError(t, c.Get(ctx, key, &sec))
	assert.Zero(t, len(sec.Data[corev1.TLSPrivateKeyKey]), "the retry blanks the key")
}

// A Secret the apiserver refuses to blank is not one the GMC wrote, and retrying
// it would stall the pool on every reconcile; a labelled ConfigMap under any other
// name is not the pool's projection at all.
func TestEgressProxyReconcile_ForeignProjectionsDoNotStallThePool(t *testing.T) {
	ep := attributingPool()
	ep.Spec.FailureAttribution = ""
	labels := map[string]string{labelAttributionManaged: "true", labelShareProxyNS: "provider", labelShareProxyNam: "shared"}
	name := proxyAttributionName("provider", "shared")
	planted := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "attacker", Name: name, Labels: labels}}
	renamed := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "attacker", Name: "other", Labels: labels}}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "attacker", Name: name},
		Data:       map[string][]byte{corev1.TLSPrivateKeyKey: []byte("x")},
	}
	otherSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "attacker", Name: "other"},
		Data:       map[string][]byte{corev1.TLSPrivateKeyKey: []byte("x")},
	}
	c := interceptor.NewClient(withGMCSecretVerbs(fake.NewClientBuilder().WithScheme(egressProxyTestScheme(t)).
		WithObjects(ep, planted, renamed, secret, otherSecret).WithStatusSubresource(ep).Build()), interceptor.Funcs{
		Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if s, ok := obj.(*corev1.Secret); ok && s.Namespace == "attacker" {
				return apierrors.NewInvalid(corev1.SchemeGroupVersion.WithKind("Secret").GroupKind(), s.Name, nil)
			}
			return cl.Update(ctx, obj, opts...)
		},
	})
	ctx := context.Background()
	r := &EgressProxyReconciler{Client: c, Scheme: c.Scheme(), IPCache: &IPRangeCache{}, ProxyImage: "proxy:test"}
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "provider", Name: "shared"}})
	require.NoError(t, err)

	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "provider", Name: "shared-proxy"}, &appsv1.Deployment{}),
		"the pool never provisioned")
	assert.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(planted), &corev1.ConfigMap{})),
		"the projection-named ConfigMap is withdrawn even though its Secret could not be blanked")
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(renamed), &corev1.ConfigMap{}),
		"a ConfigMap under another name is not the pool's to withdraw")
}

// A consumer's projected Secret the apiserver will not update fails that
// consumer's projection only: the pool's children and every other consumer's
// projection still reconcile, and the pool is Degraded naming the namespace.
func TestEgressProxyReconcile_UnwritableConsumerSecretDoesNotStallThePool(t *testing.T) {
	ep := attributingPool("team-a", "team-b")
	name := proxyAttributionName("provider", "shared")
	planted := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: name},
		Data:       map[string][]byte{corev1.TLSPrivateKeyKey: []byte("x")},
	}
	c := interceptor.NewClient(withGMCSecretVerbs(fake.NewClientBuilder().WithScheme(egressProxyTestScheme(t)).
		WithObjects(ep, gatewayUsing("team-a", true), gatewayUsing("team-b", true), planted).
		WithStatusSubresource(ep, &appsv1.Deployment{}).Build()), interceptor.Funcs{
		Update: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if s, ok := obj.(*corev1.Secret); ok && s.Namespace == "team-a" {
				return apierrors.NewInvalid(corev1.SchemeGroupVersion.WithKind("Secret").GroupKind(), s.Name, nil)
			}
			return cl.Update(ctx, obj, opts...)
		},
	})
	ctx := context.Background()
	reconcilePool(t, c)
	markRolledOut(t, c)
	// Removed so the reconcile below must reach a child after the projection.
	svcKey := types.NamespacedName{Namespace: "provider", Name: "shared-proxy"}
	require.NoError(t, c.Delete(ctx, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: svcKey.Namespace, Name: svcKey.Name}}))

	r := &EgressProxyReconciler{Client: c, Scheme: c.Scheme(), IPCache: &IPRangeCache{}, ProxyImage: "proxy:test"}
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "provider", Name: "shared"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), `project failure attribution: project client certificate into "team-a"`)

	require.NoError(t, c.Get(ctx, svcKey, &corev1.Service{}), "the pool's children after the projection still apply")
	var sec corev1.Secret
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "team-b", Name: name}, &sec), "the other consumer is still projected")
	assert.NotEmpty(t, sec.Data[corev1.TLSPrivateKeyKey])

	var got gmcv2.EgressProxy
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "provider", Name: "shared"}, &got))
	degraded := meta.FindStatusCondition(got.Status.Conditions, gmcv2.ConditionDegraded)
	require.NotNil(t, degraded)
	assert.Equal(t, metav1.ConditionTrue, degraded.Status)
	assert.Contains(t, degraded.Message, `"team-a"`, "the condition names the consumer whose projection failed")
}

func TestApplyAttributionEgress_AdmitsThePortRangeAndTheReadPort(t *testing.T) {
	workload := &networkingv1.NetworkPolicy{}
	agc := &networkingv1.NetworkPolicy{}
	applyAttributionEgress(workload, agc, []remoteProxy{{Namespace: "provider", Name: "shared"}})

	require.Len(t, workload.Spec.Egress, 1)
	rule := workload.Spec.Egress[0]
	assert.Equal(t, int32(8100), rule.Ports[0].Port.IntVal)
	assert.Equal(t, int32(8132), *rule.Ports[0].EndPort)
	require.Len(t, rule.To, 2, "the namespace's own pools and the shared one")
	assert.Equal(t, "provider", rule.To[1].NamespaceSelector.MatchLabels[corev1.LabelMetadataName])
	assert.Equal(t, "shared", rule.To[1].PodSelector.MatchLabels[egressProxyComponentLabel],
		"the shared peer keeps both selectors in one peer")

	require.Len(t, agc.Spec.Egress, 1)
	assert.Equal(t, int32(attributionReadPort), agc.Spec.Egress[0].Ports[0].Port.IntVal)
}
