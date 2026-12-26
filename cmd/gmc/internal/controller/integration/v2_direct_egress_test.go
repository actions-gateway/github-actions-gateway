//go:build integration

package integration_test

import (
	"context"
	"net"
	"testing"
	"time"

	v2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/actions-gateway/github-actions-gateway/gmc/internal/controller"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// These tests exercise the v2 direct-egress (optional-proxy) behavior (§H.10)
// against the real apiserver: a v2 ActionsGateway with no defaultProxyRef provisions
// the AGC control plane with direct egress — no proxy env on the AGC, and the AGC and
// direct-egress NetworkPolicies carrying the GitHub-CIDR allowlist (DNS + GitHub + kube
// API, never arbitrary internet) — reports proxyMode Direct + EgressUnattributed, and
// the IPRangeReconciler keeps those direct NetworkPolicies current.

// startActionsGatewayV2ReconcilerWithIPRange starts a v2 ActionsGateway reconciler
// wired to a shared IP-range cache, plus an IPRangeReconciler over that cache, for the
// duration of a test. The cache is pre-populated from the fetcher (mirroring the
// steady state after the startup fetch). Returns the IPRangeReconciler so a test can
// trigger a manual refresh, the shared cache, and the gateway reconciler's counter. A
// nil syncPeriod keeps controller-runtime's default, so no resync lands in a test.
func startActionsGatewayV2ReconcilerWithIPRange(t *testing.T, fetcher controller.GitHubIPRangeFetcher, syncPeriod *time.Duration) (*controller.IPRangeReconciler, *controller.IPRangeCache, *reconcileCounter) {
	t.Helper()
	mgrCtx, mgrCancel := context.WithCancel(ctx)
	t.Cleanup(mgrCancel)

	skipNameValidation := true
	mgr, err := ctrl.NewManager(testEnv.Config, ctrl.Options{
		Scheme:                 testScheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		LeaderElection:         false,
		Controller:             config.Controller{SkipNameValidation: &skipNameValidation},
		Cache:                  gmcCacheOptions(syncPeriod),
		NewClient:              controller.NewManagedChildClient,
	})
	require.NoError(t, err)

	if fetcher == nil {
		fetcher = &stubIPFetcher{cidrs: []net.IPNet{}}
	}
	ipCache := &controller.IPRangeCache{}
	if meta, fetchErr := fetcher.FetchIPRanges(ctx); fetchErr == nil && len(meta.CIDRs) > 0 {
		ipCache.Set(meta.CIDRs)
		ipCache.MarkRefreshed(time.Now())
	}

	counter := newReconcileCounterFor(mgr.GetClient(), func(o client.Object) bool { _, ok := o.(*v2.ActionsGateway); return ok })
	err = (&controller.ActionsGatewayV2Reconciler{
		Client:   counter,
		Scheme:   mgr.GetScheme(),
		AGCImage: "agc:test",
		IPCache:  ipCache,
	}).SetupWithManager(mgr)
	require.NoError(t, err)

	ipRangeReconciler := &controller.IPRangeReconciler{
		Client:    mgr.GetClient(),
		Fetcher:   fetcher,
		Cache:     ipCache,
		V2Enabled: true,
	}

	go func() { _ = mgr.Start(mgrCtx) }()
	return ipRangeReconciler, ipCache, counter
}

// npHasGitHubCIDR reports whether np has an egress rule with an ipBlock peer for cidr.
func npHasGitHubCIDR(np *networkingv1.NetworkPolicy, cidr string) bool {
	for _, rule := range np.Spec.Egress {
		for _, peer := range rule.To {
			if peer.IPBlock != nil && peer.IPBlock.CIDR == cidr {
				return true
			}
		}
	}
	return false
}

func TestV2_DirectEgress_ProvisionsRestrictedControlPlane(t *testing.T) {
	const ns = "v2-direct-egress"
	createNamespace(t, ns)
	createGitHubAppSecret(t, ns, "github-app")

	_, cidr, _ := net.ParseCIDR("140.82.112.0/20")
	fetcher := &stubIPFetcher{cidrs: []net.IPNet{*cidr}}

	// No defaultProxyRef ⇒ direct egress.
	ag := newV2GatewayWired("gw", ns, "github-app", "")
	require.NoError(t, k8sClient.Create(ctx, ag))
	t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), ag) })

	syncPeriod := 2 * time.Second
	startActionsGatewayV2ReconcilerWithIPRange(t, fetcher, &syncPeriod)

	// AGC Deployment comes up with NO proxy env (direct egress) and no proxy-CA mount.
	var dep appsv1.Deployment
	require.Eventually(t, func() bool {
		return k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "gw-agc"}, &dep) == nil
	}, 15*time.Second, 100*time.Millisecond, "AGC Deployment should be created in direct mode")
	assert.Empty(t, envValue(&dep, "HTTP_PROXY"), "direct egress: AGC has no HTTP_PROXY")
	assert.Empty(t, envValue(&dep, "HTTPS_PROXY"), "direct egress: AGC has no HTTPS_PROXY")
	assert.Empty(t, envValue(&dep, "PROXY_TLS_SECRET_NAME"))
	for _, v := range dep.Spec.Template.Spec.Volumes {
		assert.NotEqual(t, "proxy-ca", v.Name)
		if v.Secret != nil {
			assert.NotContains(t, v.Secret.SecretName, "-proxy-tls", "direct mode mounts no proxy-CA secret")
		}
	}

	// AGC NetworkPolicy: direct egress allows the GitHub CIDR on 443 AND keeps the
	// mandatory kube-API egress (443/6443). Restriction preserved.
	var agcNP networkingv1.NetworkPolicy
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "gw-agc"}, &agcNP))
	assert.True(t, npHasGitHubCIDR(&agcNP, "140.82.112.0/20"), "direct AGC NP allows GitHub CIDR")
	saw6443 := false
	for _, rule := range agcNP.Spec.Egress {
		for _, port := range rule.Ports {
			if port.Port != nil && port.Port.IntVal == 6443 {
				saw6443 = true
			}
		}
	}
	assert.True(t, saw6443, "AGC NP keeps the mandatory kube-API egress in direct mode")

	// The GitHub CIDR is on the direct-egress NetworkPolicy, which selects only workers
	// not labelled Proxied; the namespace-wide workload NetworkPolicy carries none and
	// default-denies ingress. The apiserver admitting directNP validates its selector.
	var workloadNP, directNP networkingv1.NetworkPolicy
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "gw-workload"}, &workloadNP))
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "gw-workload-direct"}, &directNP))
	assert.True(t, npHasGitHubCIDR(&directNP, "140.82.112.0/20"), "direct-egress NP allows GitHub CIDR")
	assert.False(t, npHasGitHubCIDR(&workloadNP, "140.82.112.0/20"), "workload NP selects proxied workers too")
	assert.Empty(t, workloadNP.Spec.Ingress, "workload NP default-denies ingress")

	// Status: proxyMode Direct + EgressUnattributed=True; not Degraded; the allowlist
	// just fetched reads current.
	require.Eventually(t, func() bool {
		var got v2.ActionsGateway
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "gw"}, &got); err != nil {
			return false
		}
		unattr := findCondition(got.Status.Conditions, v2.ConditionEgressUnattributed)
		degraded := findCondition(got.Status.Conditions, v2.ConditionDegraded)
		stale := findCondition(got.Status.Conditions, v2.ConditionEgressRulesStale)
		return got.Status.ProxyMode == v2.ProxyModeDirect &&
			unattr != nil && unattr.Status == metav1.ConditionTrue && unattr.Reason == v2.ReasonDirectEgress &&
			degraded != nil && degraded.Status == metav1.ConditionFalse &&
			stale != nil && stale.Status == metav1.ConditionFalse && stale.Reason == v2.ReasonRefreshCurrent
	}, 15*time.Second, 100*time.Millisecond, "status should report proxyMode Direct + EgressUnattributed=True + EgressRulesStale=False, not Degraded")
}

func TestV2_DirectEgress_IPRangeRefreshUpdatesDirectPolicies(t *testing.T) {
	const ns = "v2-direct-iprange"
	createNamespace(t, ns)
	createGitHubAppSecret(t, ns, "github-app")

	_, cidr1, _ := net.ParseCIDR("140.82.112.0/20")
	fetcher := &stubIPFetcher{cidrs: []net.IPNet{*cidr1}}

	ag := newV2GatewayWired("gw", ns, "github-app", "") // direct
	require.NoError(t, k8sClient.Create(ctx, ag))
	t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), ag) })

	// No resync: a reconcile that read the cache before the refresh would otherwise
	// race it and write the old range back.
	ipRangeReconciler, _, reconciles := startActionsGatewayV2ReconcilerWithIPRange(t, fetcher, nil)

	// Wait for the AGC and direct-egress NetworkPolicies to carry the first CIDR.
	require.Eventually(t, func() bool {
		var agcNP, directNP networkingv1.NetworkPolicy
		if k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "gw-agc"}, &agcNP) != nil {
			return false
		}
		if k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "gw-workload-direct"}, &directNP) != nil {
			return false
		}
		return npHasGitHubCIDR(&agcNP, "140.82.112.0/20") && npHasGitHubCIDR(&directNP, "140.82.112.0/20")
	}, 15*time.Second, 100*time.Millisecond, "direct NetworkPolicies should carry the initial CIDR")

	// The AGC never goes Ready without a kubelet, so the gateway requeues every 15s.
	// Two quiet seconds after the last reconcile leave the rest of that interval for
	// the refresh and the read below.
	last, since := reconciles.startedIn(ns), time.Now()
	require.Eventually(t, func() bool {
		if n := reconciles.startedIn(ns); n != last {
			last, since = n, time.Now()
		}
		return time.Since(since) >= 2*time.Second
	}, 30*time.Second, 50*time.Millisecond, "the gateway's reconciles should go quiet")

	// GitHub rotates ranges: the fetcher now returns a second CIDR.
	_, cidr2, _ := net.ParseCIDR("1.2.3.0/24")
	fetcher.SetCIDRs([]net.IPNet{*cidr1, *cidr2})
	ipRangeReconciler.ReconcileNow(ctx)

	// The refresh's own patch wakes the gateway reconciler, so a reconcile here is
	// expected. The requeue is the one trigger that could write the range without it,
	// and it is not due yet.
	var agcNP, directNP networkingv1.NetworkPolicy
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "gw-agc"}, &agcNP))
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "gw-workload-direct"}, &directNP))
	assert.True(t, npHasGitHubCIDR(&agcNP, "1.2.3.0/24") && npHasGitHubCIDR(&directNP, "1.2.3.0/24") &&
		npHasGitHubCIDR(&agcNP, "140.82.112.0/20") && npHasGitHubCIDR(&directNP, "140.82.112.0/20"),
		"IP refresh must patch the direct-egress NetworkPolicies with the new CIDR")
	assert.Less(t, time.Since(since), 14*time.Second, "the read must land before the gateway's 15s requeue")
}
