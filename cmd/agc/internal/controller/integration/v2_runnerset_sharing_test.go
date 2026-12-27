//go:build integration

package integration_test

import (
	"context"
	"testing"
	"time"

	"github.com/actions-gateway/github-actions-gateway/agc/internal/controller"
	"github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// The consumer half of cross-namespace EgressProxy sharing (M4, §H.9).
//
// The AGC never evaluates allowedNamespaces and never reads the remote EgressProxy:
// its cache and Role are scoped to its own namespace, so it cannot. The GMC decides
// consent and projects a ConfigMap into the consumer namespace, and the AGC treats
// that projection's presence as the grant. These tests drive the AGC against the
// projection directly, standing in for the GMC, which is what lets them assert the
// AGC's own fail-closed behaviour rather than the GMC's.

const sharedProxyNS = "v2-rs-share-provider"

// shareRecheck pulls the production one-minute share re-check (§H.9) down to
// something a test can wait out. It is the RunnerSet's only event source for a
// projected share in either direction of the grant — the AGC may get that ConfigMap
// but not watch it — so a test that revokes or grants one has to set it.
const shareRecheck = 200 * time.Millisecond

func withShareRecheck(r *controller.RunnerSetReconciler) {
	r.ProxyShareRecheckInterval = shareRecheck
}

// projectedShareName is the legacy name, the only one a v2.2 GMC writes. Spelled out
// here rather than imported so a change to the derivation fails.
func projectedShareName(proxyNS, proxyName string) string {
	return "proxy-share-" + proxyNS + "-" + proxyName
}

// newProjectedShare builds what the GMC writes into a granted consumer namespace.
func newProjectedShare(consumerNS, proxyNS, proxyName string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      projectedShareName(proxyNS, proxyName),
			Namespace: consumerNS,
			Labels:    map[string]string{"actions-gateway/proxy-share": "true"},
		},
		Data: map[string]string{
			"ca.crt":          "-----BEGIN CERTIFICATE-----\nstub\n-----END CERTIFICATE-----\n",
			"proxy-host":      proxyName + "-proxy." + proxyNS + ".svc.cluster.local",
			"proxy-port":      "8080",
			"proxy-namespace": proxyNS,
			"proxy-name":      proxyName,
			"no-proxy":        "",
		},
	}
}

// A cross-namespace proxyRef with no projection must fail closed. This is the
// consumer-side expression of the security property: the AGC has no way to reach the
// remote proxy's spec, so absent a grant it must refuse rather than assume.
func TestV2_RunnerSet_UngrantedCrossNamespaceProxy_FailsClosed(t *testing.T) {
	const ns = "v2-rs-share-denied"
	createNSForAGC(t, ns)
	startRunnerSetReconciler(t)

	require.NoError(t, k8sClient.Create(ctx, newGatewayForSet("gw", ns, "")))
	require.NoError(t, k8sClient.Create(ctx, newRunnerTemplate("tmpl", ns)))
	rs := newRunnerSet("set", ns, "gw")
	rs.Spec.ProxyRef = &v2.ProxyObjectRef{Name: "shared", Namespace: sharedProxyNS}
	require.NoError(t, k8sClient.Create(ctx, rs))
	t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), rs) })

	waitForSetReadyReason(t, ns, "set", metav1.ConditionFalse, v2.ReasonProxyShareNotGranted)
}

// With the projection in place the same reference resolves, and withdrawing it puts
// the set back to fail-closed. The revocation leg is the one that matters: a grant
// that cannot be taken back is not a grant.
//
// The revoke wait is satisfied by the share re-check or by an incidental listener
// wake, and cannot tell them apart — which is why it flaked before the re-check
// existed. GrantArrivingLaterResolves below is the leg that proves the poll,
// having no incidental wake available to it.
func TestV2_RunnerSet_GrantedCrossNamespaceProxy_ResolvesAndRevokes(t *testing.T) {
	const ns = "v2-rs-share-granted"
	createNSForAGC(t, ns)
	startRunnerSetReconciler(t, withShareRecheck)

	require.NoError(t, k8sClient.Create(ctx, newGatewayForSet("gw", ns, "")))
	require.NoError(t, k8sClient.Create(ctx, newRunnerTemplate("tmpl", ns)))

	share := newProjectedShare(ns, sharedProxyNS, "shared")
	require.NoError(t, k8sClient.Create(ctx, share))

	rs := newRunnerSet("set", ns, "gw")
	rs.Spec.ProxyRef = &v2.ProxyObjectRef{Name: "shared", Namespace: sharedProxyNS}
	require.NoError(t, k8sClient.Create(ctx, rs))
	t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), rs) })

	waitForSetReadyReason(t, ns, "set", metav1.ConditionTrue, v2.ReasonListenerActive)

	// Revoke: the GMC deletes the projection when the grant is withdrawn.
	require.NoError(t, k8sClient.Delete(ctx, share))
	waitForSetReadyReason(t, ns, "set", metav1.ConditionFalse, v2.ReasonProxyShareNotGranted)
}

// A grant that arrives after the reference does must resolve it. This is the same
// missing-referent → referent-appears contract §H.7 gives every other reference, and
// the projection is the one referent the AGC cannot watch: its Role grants get on
// ConfigMaps and not list/watch, so no informer fires when the GMC writes it.
//
// The share re-check is the only thing that can satisfy this wait. A set sitting
// ProxyShareNotGranted has had both listeners stopped, so nothing pushes the wake
// channel, it owns no worker pods, and its own spec does not change — remove the
// requeue and this goes red at the full Eventually budget while
// FailsClosedUntilRefsResolve, which does the same thing with watched referents,
// still passes in under a second.
func TestV2_RunnerSet_CrossNamespaceProxy_GrantArrivingLaterResolves(t *testing.T) {
	const ns = "v2-rs-share-late"
	createNSForAGC(t, ns)
	startRunnerSetReconciler(t, withShareRecheck)

	require.NoError(t, k8sClient.Create(ctx, newGatewayForSet("gw", ns, "")))
	require.NoError(t, k8sClient.Create(ctx, newRunnerTemplate("tmpl", ns)))
	rs := newRunnerSet("set", ns, "gw")
	rs.Spec.ProxyRef = &v2.ProxyObjectRef{Name: "shared", Namespace: sharedProxyNS}
	require.NoError(t, k8sClient.Create(ctx, rs))
	t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), rs) })

	waitForSetReadyReason(t, ns, "set", metav1.ConditionFalse, v2.ReasonProxyShareNotGranted)

	// The GMC projects the share once the provider consents.
	require.NoError(t, k8sClient.Create(ctx, newProjectedShare(ns, sharedProxyNS, "shared")))
	waitForSetReadyReason(t, ns, "set", metav1.ConditionTrue, v2.ReasonListenerActive)
}

// newCurrentShare is newProjectedShare under the current name. legacyName is set on one
// the GMC also wrote under its legacy name.
func newCurrentShare(consumerNS, proxyNS, proxyName, legacyName string) *corev1.ConfigMap {
	cm := newProjectedShare(consumerNS, proxyNS, proxyName)
	cm.Name = "proxy-share." + proxyNS + "." + proxyName
	if legacyName != "" {
		cm.Data["legacy-name"] = legacyName
	}
	return cm
}

// startSharedSet starts the reconciler and a RunnerSet whose workers egress through
// proxyName in proxyNS, over the given projections.
func startSharedSet(t *testing.T, ns, proxyNS, proxyName string, shares ...*corev1.ConfigMap) {
	t.Helper()
	createNSForAGC(t, ns)
	startRunnerSetReconciler(t, withShareRecheck)
	require.NoError(t, k8sClient.Create(ctx, newGatewayForSet("gw", ns, "")))
	require.NoError(t, k8sClient.Create(ctx, newRunnerTemplate("tmpl", ns)))
	for _, share := range shares {
		require.NoError(t, k8sClient.Create(ctx, share))
	}
	rs := newRunnerSet("set", ns, "gw")
	rs.Spec.ProxyRef = &v2.ProxyObjectRef{Name: proxyName, Namespace: proxyNS}
	require.NoError(t, k8sClient.Create(ctx, rs))
	t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), rs) })
}

// The reference stays resolved while the GMC beside this AGC goes from writing the
// legacy name alone, to both, to the current name alone.
func TestV2_RunnerSet_SharedProxy_StaysResolvedAcrossTheProjectionRename(t *testing.T) {
	const ns = "v2-rs-share-rename"
	legacy := newProjectedShare(ns, sharedProxyNS, "shared")
	startSharedSet(t, ns, sharedProxyNS, "shared", legacy)
	waitForSetReadyReason(t, ns, "set", metav1.ConditionTrue, v2.ReasonListenerActive)

	staysReady := func(step string) {
		t.Helper()
		require.Never(t, func() bool {
			var rs v2.RunnerSet
			if k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "set"}, &rs) != nil {
				return false
			}
			return !meta.IsStatusConditionTrue(rs.Status.Conditions, v2.ConditionReady)
		}, 10*shareRecheck, shareRecheck/4, "the set lost its proxy once the GMC wrote %s", step)
	}
	current := newCurrentShare(ns, sharedProxyNS, "shared", legacy.Name)
	require.NoError(t, k8sClient.Create(ctx, current))
	staysReady("both names")
	delete(current.Data, "legacy-name")
	require.NoError(t, k8sClient.Update(ctx, current))
	require.NoError(t, k8sClient.Delete(ctx, legacy))
	staysReady("the current name alone")

	// The control: the re-check that kept the set Ready still sees a revocation.
	require.NoError(t, k8sClient.Delete(ctx, current))
	waitForSetReadyReason(t, ns, "set", metav1.ConditionFalse, v2.ReasonProxyShareNotGranted)
}

// A GMC rolled back to v2.2 withdraws a grant by deleting the legacy share, the only one
// it knows, so the share left under the current name must not keep the grant alive.
func TestV2_RunnerSet_SharedProxy_LegacyWithdrawalRevokesTheCurrentShareToo(t *testing.T) {
	const ns = "v2-rs-share-rollback"
	legacy := newProjectedShare(ns, sharedProxyNS, "shared")
	startSharedSet(t, ns, sharedProxyNS, "shared", legacy, newCurrentShare(ns, sharedProxyNS, "shared", legacy.Name))
	waitForSetReadyReason(t, ns, "set", metav1.ConditionTrue, v2.ReasonListenerActive)

	require.NoError(t, k8sClient.Delete(ctx, legacy))
	waitForSetReadyReason(t, ns, "set", metav1.ConditionFalse, v2.ReasonProxyShareNotGranted)
}

// Another pool holding the legacy name both derive does not stop a set resolving its own.
func TestV2_RunnerSet_SharedProxy_ResolvesBesideACollidingLegacyShare(t *testing.T) {
	const ns = "v2-rs-share-collide"
	other := newProjectedShare(ns, "a-b", "c")
	require.Equal(t, other.Name, projectedShareName("a", "b-c"), "the premise: the two legacy names collide")
	startSharedSet(t, ns, "a", "b-c", other)
	waitForSetReadyReason(t, ns, "set", metav1.ConditionFalse, v2.ReasonProxyShareNotGranted)

	require.NoError(t, k8sClient.Create(ctx, newCurrentShare(ns, "a", "b-c", "")))
	waitForSetReadyReason(t, ns, "set", metav1.ConditionTrue, v2.ReasonListenerActive)
}
