//go:build integration

package integration_test

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	gmcv2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/actions-gateway/github-actions-gateway/gmc/internal/controller"
	"github.com/onsi/gomega"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	eventsv1 "k8s.io/api/events/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// These tests exercise the CNI-native FQDN egress opt-in on the v2 EgressProxy
// reconciler end-to-end against the real apiserver: the FQDN intent under the cilium
// backend emits a CiliumNetworkPolicy, drops the GitHub CIDR rule from the standard
// NetworkPolicy (fail-closed), and removes the other-mode policy; under the calico
// backend with open-source Calico's schema it is refused. The CIDR default is covered
// by the existing v2_egressproxy_test.go emission test, and the gke backend by
// v2_egressproxy_gke_fqdn_test.go.

var (
	ciliumGVK = schema.GroupVersionKind{Group: "cilium.io", Version: "v2", Kind: "CiliumNetworkPolicy"}
	calicoGVK = schema.GroupVersionKind{Group: "projectcalico.org", Version: "v3", Kind: "NetworkPolicy"}
)

func getCNIPolicy(t *testing.T, ns, name string, gvk schema.GroupVersionKind) (*unstructured.Unstructured, error) {
	t.Helper()
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, u)
	return u, err
}

// stdNPHasGitHubCIDR reports whether the standard NetworkPolicy carries a port-443
// ipBlock egress rule — the CIDR-mode GitHub allowlist that FQDN mode must drop. It is
// scoped to port 443 so the DNS rule's NodeLocal link-local ipBlock (on port 53) does
// not count as a GitHub CIDR rule.
func stdNPHasGitHubCIDR(np networkingv1.NetworkPolicy) bool {
	for _, rule := range np.Spec.Egress {
		on443 := false
		for _, port := range rule.Ports {
			if port.Port != nil && port.Port.IntVal == 443 {
				on443 = true
			}
		}
		if !on443 {
			continue
		}
		for _, peer := range rule.To {
			if peer.IPBlock != nil {
				return true
			}
		}
	}
	return false
}

func TestV2_EgressProxy_FQDNModeCilium(t *testing.T) {
	const ns = "v2-ep-cilium-fqdn"
	createNamespace(t, ns)

	// Seed CIDRs so that, in CIDR mode, the standard NP *would* carry a GitHub rule —
	// proving FQDN mode drops it rather than it merely being absent for lack of data.
	ipCache := &controller.IPRangeCache{}
	_, cidr, err := net.ParseCIDR("140.82.112.0/20")
	require.NoError(t, err)
	ipCache.Set([]net.IPNet{*cidr})
	startEgressProxyReconcilerWithBackend(t, ipCache, controller.FQDNBackendCilium)

	ep := &gmcv2.EgressProxy{
		ObjectMeta: metav1.ObjectMeta{Name: egressProxyName, Namespace: ns},
		Spec:       gmcv2.EgressProxySpec{EgressPolicyMode: gmcv2.EgressPolicyModeFQDN},
	}
	require.NoError(t, k8sClient.Create(ctx, ep))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, ep) })

	fqdnName := egressProxyName + "-proxy-fqdn"

	// The CiliumNetworkPolicy is emitted, owned, scoped to 443 toFQDNs incl. api.github.com.
	var cnp *unstructured.Unstructured
	require.Eventually(t, func() bool {
		var gerr error
		cnp, gerr = getCNIPolicy(t, ns, fqdnName, ciliumGVK)
		return gerr == nil
	}, 10*time.Second, 100*time.Millisecond, "CiliumNetworkPolicy should be emitted for FQDN intent + cilium backend")

	assert.True(t, hasControllerOwnerRef(cnp.GetOwnerReferences(), egressProxyName), "Cilium policy must be owned by the EgressProxy")
	egress, found, err := unstructured.NestedSlice(cnp.Object, "spec", "egress")
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, egress, 2)
	githubRule := egress[1].(map[string]interface{})
	fqdns, found, err := unstructured.NestedSlice(githubRule, "toFQDNs")
	require.NoError(t, err)
	require.True(t, found)
	sawAPI := false
	for _, f := range fqdns {
		if f.(map[string]interface{})["matchName"] == "api.github.com" {
			sawAPI = true
		}
	}
	assert.True(t, sawAPI, "toFQDNs must include api.github.com")

	// The standard NetworkPolicy drops the GitHub CIDR rule (fail-closed posture).
	var np networkingv1.NetworkPolicy
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: proxyChildName(egressProxyName)}, &np))
	assert.False(t, stdNPHasGitHubCIDR(np), "FQDN mode must drop the GitHub CIDR egress rule from the standard NetworkPolicy")

	// The other-mode (Calico) policy must not exist.
	_, err = getCNIPolicy(t, ns, fqdnName, calicoGVK)
	assert.True(t, apierrors.IsNotFound(err), "Calico policy must be absent under the cilium backend, got %v", err)
}

// TestV2_EgressProxy_FQDNExtraDestinations proves the operator-destination
// plumbing in FQDN mode under the cilium backend: an operator destinationFQDNs entry is appended to the
// CiliumNetworkPolicy toFQDNs set and to the proxy CONNECT host-suffix env, and a
// destinationCIDRs entry lands as an ipBlock peer on the standard NetworkPolicy
// (which is applied in FQDN mode too) and in PROXY_ALLOWED_CIDRS.
func TestV2_EgressProxy_FQDNExtraDestinations(t *testing.T) {
	const ns = "v2-ep-cilium-extra"
	createNamespace(t, ns)
	startEgressProxyReconcilerWithBackend(t, nil, controller.FQDNBackendCilium)

	const destFQDN = "proxy.golang.org"
	const destCIDR = "199.36.153.8/30"
	ep := &gmcv2.EgressProxy{
		ObjectMeta: metav1.ObjectMeta{Name: egressProxyName, Namespace: ns},
		Spec: gmcv2.EgressProxySpec{
			EgressPolicyMode: gmcv2.EgressPolicyModeFQDN,
			DestinationFQDNs: []string{destFQDN},
			DestinationCIDRs: []string{destCIDR},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, ep))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, ep) })

	fqdnName := egressProxyName + "-proxy-fqdn"
	var cnp *unstructured.Unstructured
	require.Eventually(t, func() bool {
		var gerr error
		cnp, gerr = getCNIPolicy(t, ns, fqdnName, ciliumGVK)
		return gerr == nil
	}, 10*time.Second, 100*time.Millisecond, "CiliumNetworkPolicy should be emitted")

	// The extra FQDN is appended to the GitHub toFQDNs set (as a matchName entry).
	egress, found, err := unstructured.NestedSlice(cnp.Object, "spec", "egress")
	require.NoError(t, err)
	require.True(t, found)
	githubRule := egress[len(egress)-1].(map[string]interface{})
	fqdns, found, err := unstructured.NestedSlice(githubRule, "toFQDNs")
	require.NoError(t, err)
	require.True(t, found)
	sawExtra, sawGitHub := false, false
	for _, f := range fqdns {
		switch f.(map[string]interface{})["matchName"] {
		case destFQDN:
			sawExtra = true
		case "api.github.com":
			sawGitHub = true
		}
	}
	assert.True(t, sawExtra, "toFQDNs must include the operator destinationFQDNs entry")
	assert.True(t, sawGitHub, "toFQDNs must still include the implicit GitHub hostnames")

	// The FQDN policy is applied before the Deployment, so seeing it is not enough.
	waitForProxyPass(t, ns, proxyChildName(egressProxyName))

	// Deployment env: opted in, GitHub + extra FQDN in host suffixes, CIDR set.
	var dep appsv1.Deployment
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: proxyChildName(egressProxyName)}, &dep))
	env := containerEnv(t, dep)
	assert.Contains(t, env["PROXY_ALLOWED_HOST_SUFFIXES"], destFQDN)
	assert.Contains(t, env["PROXY_ALLOWED_HOST_SUFFIXES"], "api.github.com")
	assert.Equal(t, destCIDR, env["PROXY_ALLOWED_CIDRS"])

	// Standard NetworkPolicy (applied in FQDN mode too) carries the CIDR ipBlock.
	var np networkingv1.NetworkPolicy
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: proxyChildName(egressProxyName)}, &np))
	assert.True(t, npHasCIDRPeer(np, destCIDR), "destinationCIDRs must become an ipBlock peer even in FQDN mode")
}

// TestV2_EgressProxy_FQDNCarriesReferrerGHESHost: the GitHub host a tenant uses lives
// on the referring ActionsGateway, not on the EgressProxy, so a pool reading only its
// own spec would give an FQDN-mode GHES tenant a policy naming six public hosts and
// nothing its traffic touches. The gateway is applied AFTER the pool is Ready and the
// reconciles its Ready status write queued have drained, so the assertion also proves
// the referrer watch edge fires: with the suite's 2s resync disabled and no not-ready
// requeue left running, nothing else can re-enqueue the proxy (the quota-watch test's
// setup, for the same reason).
func TestV2_EgressProxy_FQDNCarriesReferrerGHESHost(t *testing.T) {
	const ns = "v2-ep-cilium-ghes"
	const ghesHost = "ghes.example.com"
	createNamespace(t, ns)
	createGitHubAppSecret(t, ns, "github-app")

	// A freshly-refreshed cache keeps EgressRulesStale quiet (vacuously here — FQDN
	// mode is not CIDR-refreshed). The periodic egress recheck is not affected by
	// cache state: it requeues every threshold/8 (~6h), far past this test either way.
	ipCache := &controller.IPRangeCache{}
	ipCache.MarkRefreshed(time.Now())
	reconciles := startEgressProxyReconcilerOpts(t, ipCache, controller.FQDNBackendCilium, nil)

	ep := &gmcv2.EgressProxy{
		ObjectMeta: metav1.ObjectMeta{Name: egressProxyName, Namespace: ns},
		Spec: gmcv2.EgressProxySpec{
			EgressPolicyMode: gmcv2.EgressPolicyModeFQDN,
			MinReplicas:      ptr32(1),
		},
	}
	require.NoError(t, k8sClient.Create(ctx, ep))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, ep) })

	fqdnName := egressProxyName + "-proxy-fqdn"
	require.Eventually(t, func() bool {
		_, gerr := getCNIPolicy(t, ns, fqdnName, ciliumGVK)
		return gerr == nil
	}, 10*time.Second, 100*time.Millisecond, "CiliumNetworkPolicy should be emitted")

	// envtest runs no kubelet, so drive the pool Ready by hand — a not-ready pool
	// short-requeues, and that requeue alone would carry the gateway in.
	g := gomega.NewWithT(t)
	depKey := types.NamespacedName{Namespace: ns, Name: proxyChildName(egressProxyName)}
	var dep appsv1.Deployment
	g.Eventually(func() error {
		return k8sClient.Get(ctx, depKey, &dep)
	}, 20*time.Second, 100*time.Millisecond).Should(gomega.Succeed())
	dep.Status.Replicas = 1
	dep.Status.ReadyReplicas = 1
	require.NoError(t, k8sClient.Status().Update(ctx, &dep))

	g.Eventually(func() *metav1.Condition {
		return egressProxyCondition(t, ns, egressProxyName, gmcv2.ConditionReady)
	}, 20*time.Second, 100*time.Millisecond).Should(
		gomega.HaveField("Status", metav1.ConditionTrue),
		"the pool must be Ready before the gateway lands")
	reconciles.waitIdle(t, ns, time.Second)

	// No referrer yet: the appliance is absent, which is the defect being fixed.
	cnp, err := getCNIPolicy(t, ns, fqdnName, ciliumGVK)
	require.NoError(t, err)
	require.False(t, ciliumPolicyAllowsFQDN(t, cnp, ghesHost),
		"no referrer binds a GHES host yet")

	gw := newV2GatewayWired("ghesgw", ns, "github-app", egressProxyName)
	gw.Spec.GitHubURL = "https://" + ghesHost + "/example-org"
	require.NoError(t, k8sClient.Create(ctx, gw))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, gw) })

	require.Eventually(t, func() bool {
		u, gerr := getCNIPolicy(t, ns, fqdnName, ciliumGVK)
		if gerr != nil {
			return false
		}
		return ciliumPolicyAllowsFQDN(t, u, ghesHost)
	}, 15*time.Second, 100*time.Millisecond,
		"the referring gateway's GHES host must reach the emitted toFQDNs set")

	// The built-in public set is additive, never replaced.
	cnp, err = getCNIPolicy(t, ns, fqdnName, ciliumGVK)
	require.NoError(t, err)
	assert.True(t, ciliumPolicyAllowsFQDN(t, cnp, "api.github.com"),
		"the implicit GitHub hostnames must survive")
}

// TestV2_EgressProxy_FQDNOmitsUnallowlistedReferrerHost: githubURL is
// tenant-authored, so an FQDN-mode pool's policy must not allow TCP/443 to any
// hostname a tenant puts there, since the same host in spec.destinationFQDNs is
// refused at admission. Three gateways bind one pool: the suite's allowlisted
// appliance, a host on no allowlist, and a wildcard whose parent domain is
// allowlisted. Only the first may reach the emitted policy or the CONNECT allowlist,
// and the condition names the other two.
func TestV2_EgressProxy_FQDNOmitsUnallowlistedReferrerHost(t *testing.T) {
	const (
		ns          = "v2-ep-cilium-refused"
		allowedHost = "ghes.example.com"
		refusedHost = "exfil.example.net"
		// CoversFQDN reads this as golang.org, which the suite allowlists; emitted, it
		// would be a Cilium matchPattern admitting every host under golang.org.
		wildcardHost = "*.golang.org"
	)
	createNamespace(t, ns)
	createGitHubAppSecret(t, ns, "github-app")
	startEgressProxyReconcilerWithBackend(t, nil, controller.FQDNBackendCilium)

	ep := &gmcv2.EgressProxy{
		ObjectMeta: metav1.ObjectMeta{Name: egressProxyName, Namespace: ns},
		Spec: gmcv2.EgressProxySpec{
			EgressPolicyMode: gmcv2.EgressPolicyModeFQDN,
			MinReplicas:      ptr32(1),
			// Opts the proxy in to its CONNECT allowlist, the second emitted surface.
			DestinationFQDNs: []string{"proxy.golang.org"},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, ep))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, ep) })

	for _, bound := range []struct{ name, host string }{
		{"refusedgw", refusedHost}, {"wildgw", wildcardHost}, {"allowedgw", allowedHost},
	} {
		gw := newV2GatewayWired(bound.name, ns, "github-app", egressProxyName)
		gw.Spec.GitHubURL = "https://" + bound.host + "/example-org"
		require.NoError(t, k8sClient.Create(ctx, gw), "gateway bound to %s", bound.host)
		t.Cleanup(func() { _ = k8sClient.Delete(ctx, gw) })
	}

	g := gomega.NewWithT(t)
	g.Eventually(func() *metav1.Condition {
		return egressProxyCondition(t, ns, egressProxyName, gmcv2.ConditionGitHubEgressIncomplete)
	}, 20*time.Second, 100*time.Millisecond).Should(gomega.And(
		gomega.HaveField("Status", metav1.ConditionTrue),
		gomega.HaveField("Reason", gmcv2.ReasonGitHubHostNotAllowlisted),
		gomega.HaveField("Message", gomega.ContainSubstring(refusedHost)),
		gomega.HaveField("Message", gomega.ContainSubstring(wildcardHost)),
		gomega.HaveField("Message", gomega.Not(gomega.ContainSubstring(allowedHost))),
		gomega.HaveField("Message", gomega.ContainSubstring("--allowed-egress-fqdns")),
	), "the condition must name both refused hosts and the remedy")

	// The status write follows the policy and Deployment applies in one reconcile, so
	// the condition above means both children have been built with the two refused
	// referrers in view, and stay so. The allowlisted gateway is created last and may
	// not have been in that reconcile, so wait for its host before reading the rest.
	fqdnName := egressProxyName + "-proxy-fqdn"
	var entries []string
	g.Eventually(func() []string {
		cnp, err := getCNIPolicy(t, ns, fqdnName, ciliumGVK)
		if err != nil {
			return nil
		}
		entries = ciliumPolicyFQDNEntries(t, cnp)
		return entries
	}, 20*time.Second, 100*time.Millisecond).Should(gomega.ContainElement(allowedHost),
		"an allowlisted appliance is still carried")
	assert.Contains(t, entries, "api.github.com")
	assert.Contains(t, entries, "proxy.golang.org", "destinationFQDNs are unaffected")
	assert.NotContains(t, entries, refusedHost, "a host on no allowlist must not reach the policy")
	assert.NotContains(t, entries, wildcardHost, "a wildcard host must not reach the policy as a pattern")

	var suffixes string
	g.Eventually(func() string {
		var dep appsv1.Deployment
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: proxyChildName(egressProxyName)}, &dep); err != nil {
			return ""
		}
		suffixes = containerEnv(t, dep)["PROXY_ALLOWED_HOST_SUFFIXES"]
		return suffixes
	}, 20*time.Second, 100*time.Millisecond).Should(gomega.ContainSubstring(allowedHost))
	assert.NotContains(t, suffixes, refusedHost)
	assert.NotContains(t, suffixes, wildcardHost)
}

// ciliumPolicyFQDNEntries returns every matchName and matchPattern value in the
// policy's GitHub egress rule.
func ciliumPolicyFQDNEntries(t *testing.T, cnp *unstructured.Unstructured) []string {
	t.Helper()
	egress, found, err := unstructured.NestedSlice(cnp.Object, "spec", "egress")
	require.NoError(t, err)
	require.True(t, found)
	fqdns, found, err := unstructured.NestedSlice(egress[len(egress)-1].(map[string]interface{}), "toFQDNs")
	require.NoError(t, err)
	require.True(t, found)
	var out []string
	for _, f := range fqdns {
		for _, v := range f.(map[string]interface{}) {
			out = append(out, v.(string))
		}
	}
	return out
}

// ciliumPolicyAllowsFQDN reports whether the policy's GitHub egress rule names the
// given host as an exact matchName entry.
func ciliumPolicyAllowsFQDN(t *testing.T, cnp *unstructured.Unstructured, host string) bool {
	t.Helper()
	egress, found, err := unstructured.NestedSlice(cnp.Object, "spec", "egress")
	require.NoError(t, err)
	require.True(t, found)
	fqdns, found, err := unstructured.NestedSlice(egress[len(egress)-1].(map[string]interface{}), "toFQDNs")
	require.NoError(t, err)
	require.True(t, found)
	for _, f := range fqdns {
		if f.(map[string]interface{})["matchName"] == host {
			return true
		}
	}
	return false
}

// openCalicoPolicy is what an open-source Calico server stored from the policy GMC
// releases before this check wrote: the domains are gone, so the rule admits every
// address on TCP 443.
func openCalicoPolicy(ns string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": calicoGVK.GroupVersion().String(),
		"kind":       calicoGVK.Kind,
		"metadata":   map[string]interface{}{"name": egressProxyName + "-proxy-fqdn", "namespace": ns},
		"spec": map[string]interface{}{
			"selector": "actions-gateway.com/egress-proxy == '" + egressProxyName + "'",
			"types":    []interface{}{"Egress"},
			"egress": []interface{}{map[string]interface{}{
				"action": "Allow", "protocol": "TCP",
				"destination": map[string]interface{}{"ports": []interface{}{int64(443)}},
			}},
		},
	}}
}

// TestV2_EgressProxy_PublishedBlobHostsRefresh: a /meta refresh that changes GitHub's
// storage account list reaches an idle pool's FQDN policy and CONNECT allowlist. The
// reconciler runs with no resync and the pool is Ready and drained, so only the
// cache's change signal can requeue it.
func TestV2_EgressProxy_PublishedBlobHostsRefresh(t *testing.T) {
	const (
		ns    = "v2-ep-blob-refresh"
		hostA = "productionresultssa0.blob.core.windows.net"
		hostB = "productionresultssa1.blob.core.windows.net"
	)
	createNamespace(t, ns)
	_, cidr, err := net.ParseCIDR("140.82.112.0/20")
	require.NoError(t, err)
	fetcher := &stubIPFetcher{cidrs: []net.IPNet{*cidr}, blobHosts: []string{hostA}}
	ipCache := &controller.IPRangeCache{}
	refresh := (&controller.IPRangeReconciler{Client: k8sClient, Fetcher: fetcher, Cache: ipCache}).ReconcileNow
	refresh(ctx)
	reconciles := startEgressProxyReconcilerOpts(t, ipCache, controller.FQDNBackendCilium, nil)

	ep := &gmcv2.EgressProxy{
		ObjectMeta: metav1.ObjectMeta{Name: egressProxyName, Namespace: ns},
		Spec: gmcv2.EgressProxySpec{
			EgressPolicyMode: gmcv2.EgressPolicyModeFQDN,
			MinReplicas:      ptr32(1),
			DestinationFQDNs: []string{"proxy.golang.org"},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, ep))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, ep) })

	g := gomega.NewWithT(t)
	depKey := types.NamespacedName{Namespace: ns, Name: proxyChildName(egressProxyName)}
	var dep appsv1.Deployment
	g.Eventually(func() error { return k8sClient.Get(ctx, depKey, &dep) }, 20*time.Second, 100*time.Millisecond).Should(gomega.Succeed())
	dep.Status.Replicas, dep.Status.ReadyReplicas = 1, 1
	require.NoError(t, k8sClient.Status().Update(ctx, &dep))
	g.Eventually(func() *metav1.Condition {
		return egressProxyCondition(t, ns, egressProxyName, gmcv2.ConditionReady)
	}, 20*time.Second, 100*time.Millisecond).Should(gomega.HaveField("Status", metav1.ConditionTrue))
	reconciles.waitIdle(t, ns, time.Second)

	// blobHosts returns the storage hostnames each layer admits, the wildcard included.
	blobHosts := func() (policy, connect []string) {
		isBlob := func(h string) bool { return strings.HasSuffix(h, "blob.core.windows.net") }
		cnp, err := getCNIPolicy(t, ns, egressProxyName+"-proxy-fqdn", ciliumGVK)
		require.NoError(t, err)
		for _, h := range ciliumPolicyFQDNEntries(t, cnp) {
			if isBlob(h) {
				policy = append(policy, h)
			}
		}
		require.NoError(t, k8sClient.Get(ctx, depKey, &dep))
		for h := range strings.SplitSeq(containerEnv(t, dep)["PROXY_ALLOWED_HOST_SUFFIXES"], ",") {
			if isBlob(h) {
				connect = append(connect, h)
			}
		}
		return policy, connect
	}
	policy, connect := blobHosts()
	require.Equal(t, []string{hostA}, policy)
	require.Equal(t, []string{hostA}, connect)

	fetcher.SetBlobHosts([]string{hostA, hostB})
	refresh(ctx)
	g.Eventually(func() [][]string {
		policy, connect := blobHosts()
		return [][]string{policy, connect}
	}, 20*time.Second, 100*time.Millisecond).Should(gomega.Equal([][]string{{hostA, hostB}, {hostA, hostB}}))
}

// slowReader delays every Get, so a pool reconciled before the read returns shows.
type slowReader struct {
	client.Reader
	delay time.Duration
}

func (r slowReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	time.Sleep(r.delay)
	return r.Reader.Get(ctx, key, obj, opts...)
}

// TestV2_EgressProxy_FailoverKeepsBlobHosts fails a leader-elected GMC over to a standby
// that started before anything was persisted. The standby never completes a fetch, so the
// pool keeps its storage accounts only if the standby reads the persisted copy before it
// reconciles.
func TestV2_EgressProxy_FailoverKeepsBlobHosts(t *testing.T) {
	const (
		ns    = "v2-ep-blob-failover"
		hostA = "productionresultssa0.blob.core.windows.net"
		hostB = "productionresultssa1.blob.core.windows.net"
	)
	createNamespace(t, ns)
	store := func(delay time.Duration) *controller.IPRangeStore {
		return &controller.IPRangeStore{
			Reader: slowReader{k8sClient, delay}, Writer: k8sClient,
			Namespace: ns, Name: controller.IPRangeStoreName, MaxAge: 49 * time.Hour,
		}
	}
	start := func(ipCache *controller.IPRangeCache, ipStore *controller.IPRangeStore) (ctrl.Manager, *reconcileCounter, context.CancelFunc) {
		mgrCtx, cancel := context.WithCancel(ctx)
		t.Cleanup(cancel)
		lease, renew, retry, skip := 4*time.Second, 3*time.Second, 200*time.Millisecond, true
		mgr, err := ctrl.NewManager(testEnv.Config, ctrl.Options{
			Scheme:                        testScheme,
			Metrics:                       metricsserver.Options{BindAddress: "0"},
			HealthProbeBindAddress:        "0",
			LeaderElection:                true,
			LeaderElectionID:              "blob-failover",
			LeaderElectionNamespace:       ns,
			LeaderElectionReleaseOnCancel: true,
			LeaseDuration:                 &lease,
			RenewDeadline:                 &renew,
			RetryPeriod:                   &retry,
			Controller:                    config.Controller{SkipNameValidation: &skip},
			Cache:                         gmcCacheOptions(nil),
			NewClient:                     controller.NewManagedChildClient,
		})
		require.NoError(t, err)
		counter := newReconcileCounter(mgr.GetClient())
		require.NoError(t, (&controller.EgressProxyReconciler{
			Client: counter, APIReader: mgr.GetAPIReader(), Scheme: mgr.GetScheme(),
			IPCache: ipCache, IPStore: ipStore, ProxyImage: "proxy:test",
			FQDNBackend: controller.FQDNBackendCilium, EgressAllowlist: egressTestAllowlist,
			Recorder: mgr.GetEventRecorder("egressproxy-controller"),
		}).SetupWithManager(mgr))
		go func() { _ = mgr.Start(mgrCtx) }()
		return mgr, counter, cancel
	}
	elected := func(mgr ctrl.Manager) bool {
		select {
		case <-mgr.Elected():
			return true
		default:
			return false
		}
	}

	leaderCache := &controller.IPRangeCache{}
	leader, _, stopLeader := start(leaderCache, store(0))
	require.Eventually(t, func() bool { return elected(leader) }, 20*time.Second, 50*time.Millisecond)
	standbyCache := &controller.IPRangeCache{}
	standby, reconciles, _ := start(standbyCache, store(2*time.Second))

	_, cidr, err := net.ParseCIDR("140.82.112.0/20")
	require.NoError(t, err)
	fetcher := &stubIPFetcher{cidrs: []net.IPNet{*cidr}, blobHosts: []string{hostA, hostB}}
	(&controller.IPRangeReconciler{Client: k8sClient, Fetcher: fetcher, Cache: leaderCache, Store: store(0)}).ReconcileNow(ctx)

	ep := &gmcv2.EgressProxy{
		ObjectMeta: metav1.ObjectMeta{Name: egressProxyName, Namespace: ns},
		Spec:       gmcv2.EgressProxySpec{EgressPolicyMode: gmcv2.EgressPolicyModeFQDN},
	}
	require.NoError(t, k8sClient.Create(ctx, ep))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, ep) })
	policy := func() *unstructured.Unstructured {
		var u *unstructured.Unstructured
		require.Eventually(t, func() bool {
			var err error
			u, err = getCNIPolicy(t, ns, egressProxyName+"-proxy-fqdn", ciliumGVK)
			return err == nil
		}, 20*time.Second, 100*time.Millisecond)
		return u
	}
	before := policy()
	require.Subset(t, ciliumPolicyFQDNEntries(t, before), []string{hostA, hostB})
	require.False(t, elected(standby), "the standby must not lead yet")
	require.Empty(t, standbyCache.BlobHosts(), "the standby must hold nothing yet")

	stopLeader()
	require.Eventually(t, func() bool { return elected(standby) }, 20*time.Second, 50*time.Millisecond)
	require.Eventually(t, func() bool { return reconciles.startedIn(ns) > 0 }, 20*time.Second, 50*time.Millisecond, "the new leader must reconcile the pool")
	reconciles.waitIdle(t, ns, time.Second)

	after := policy()
	assert.Subset(t, ciliumPolicyFQDNEntries(t, after), []string{hostA, hostB})
	assert.Equal(t, before.GetGeneration(), after.GetGeneration(), "the takeover must not rewrite the policy, even briefly")
}

// Open-source Calico's NetworkPolicy has no destination.domains, so the calico backend
// cannot filter by hostname there. The pool must say so, and no policy may be stored.
func TestV2_EgressProxy_FQDNModeCalicoWithoutDomains(t *testing.T) {
	for _, tc := range []struct {
		name, ns string
		upgraded bool
	}{
		{name: "new pool", ns: "v2-ep-calico-new"},
		{name: "upgraded cluster holding the open policy", ns: "v2-ep-calico-upgraded", upgraded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			createNamespace(t, tc.ns)
			fqdnName := egressProxyName + "-proxy-fqdn"
			if tc.upgraded {
				require.NoError(t, k8sClient.Create(ctx, openCalicoPolicy(tc.ns)))
				_, err := getCNIPolicy(t, tc.ns, fqdnName, calicoGVK)
				require.NoError(t, err, "the open policy must be stored before the GMC starts")
			}
			startEgressProxyReconcilerWithBackend(t, &controller.IPRangeCache{}, controller.FQDNBackendCalico)

			ep := &gmcv2.EgressProxy{
				ObjectMeta: metav1.ObjectMeta{Name: egressProxyName, Namespace: tc.ns},
				Spec:       gmcv2.EgressProxySpec{EgressPolicyMode: gmcv2.EgressPolicyModeFQDN},
			}
			require.NoError(t, k8sClient.Create(ctx, ep))
			t.Cleanup(func() { _ = k8sClient.Delete(ctx, ep) })

			var degraded *metav1.Condition
			require.Eventually(t, func() bool {
				var got gmcv2.EgressProxy
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ep), &got); err != nil {
					return false
				}
				degraded = meta.FindStatusCondition(got.Status.Conditions, gmcv2.ConditionDegraded)
				return degraded != nil && degraded.Status == metav1.ConditionTrue
			}, 20*time.Second, 100*time.Millisecond, "the pool must be Degraded")
			assert.Equal(t, gmcv2.ReasonFQDNPolicyUnenforceable, degraded.Reason)
			assert.Contains(t, degraded.Message, "destination.domains", "the message must name the refused field")

			_, err := getCNIPolicy(t, tc.ns, fqdnName, calicoGVK)
			assert.True(t, apierrors.IsNotFound(err), "no Calico policy may be stored, got %v", err)

			// The apiserver rejects an Event over 1024 characters, and nothing retries it.
			wantActions := []string{"Reconcile"}
			if tc.upgraded {
				wantActions = append(wantActions, "RemovePolicy")
			}
			assert.EventuallyWithT(t, func(c *assert.CollectT) {
				var events eventsv1.EventList
				require.NoError(c, k8sClient.List(ctx, &events, client.InNamespace(tc.ns)))
				var actions []string
				for _, e := range events.Items {
					if e.Reason == gmcv2.ReasonFQDNPolicyUnenforceable {
						actions = append(actions, e.Action)
					}
				}
				assert.ElementsMatch(c, wantActions, actions)
			}, 10*time.Second, 100*time.Millisecond)

			var np networkingv1.NetworkPolicy
			require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Namespace: tc.ns, Name: proxyChildName(egressProxyName)}, &np))
			assert.False(t, stdNPHasGitHubCIDR(np), "the base policy must stay, admitting no GitHub egress")
		})
	}
}
