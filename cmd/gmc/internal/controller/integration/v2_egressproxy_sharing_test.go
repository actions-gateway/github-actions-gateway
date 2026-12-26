//go:build integration

package integration_test

import (
	"strings"
	"testing"
	"time"

	v2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// Cross-namespace EgressProxy sharing (M4, §H.9) against the real apiserver.
// The denial is a controller decision reached from two objects in two namespaces, so
// the tier has to be one where both exist and the reconciler actually runs; a fake
// client cannot show that the consent check is what gates provisioning.

const (
	shareProviderNS = "v2-share-provider"
	shareConsumerNS = "v2-share-consumer"
	sharedProxyName = "shared-pool"
)

func shareConfigMapName() string { return "proxy-share-" + shareProviderNS + "-" + sharedProxyName }

// gatewayCondition returns the named condition on a freshly-read gateway, or nil.
func gatewayCondition(t *testing.T, ns, name, condType string) *metav1.Condition {
	t.Helper()
	var ag v2.ActionsGateway
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, &ag); err != nil {
		return nil
	}
	return meta.FindStatusCondition(ag.Status.Conditions, condType)
}

// A gateway naming a proxy in another namespace that has granted nothing must not
// reach Ready, and must say why. This is the security property the whole milestone
// exists to enforce: naming a proxy from the consumer side authorizes nothing.
func TestV2_ProxySharing_UngrantedCrossNamespaceRefIsDenied(t *testing.T) {
	createNamespace(t, shareProviderNS)
	createNamespace(t, shareConsumerNS)
	startActionsGatewayV2Reconciler(t)

	ep := &v2.EgressProxy{
		ObjectMeta: metav1.ObjectMeta{Name: sharedProxyName, Namespace: shareProviderNS},
	}
	require.NoError(t, k8sClient.Create(ctx, ep))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, ep) })

	createGitHubAppSecret(t, shareConsumerNS, "share-creds")

	ag := newV2GatewayWired("share-gw", shareConsumerNS, "share-creds", "")
	ag.Spec.DefaultProxyRef = &v2.ProxyObjectRef{
		Name: sharedProxyName, Namespace: shareProviderNS,
	}
	require.NoError(t, k8sClient.Create(ctx, ag))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, ag) })

	require.Eventually(t, func() bool {
		c := gatewayCondition(t, shareConsumerNS, "share-gw", v2.ConditionDegraded)
		return c != nil && c.Reason == v2.ReasonProxyShareNotGranted
	}, 30*time.Second, 250*time.Millisecond,
		"gateway did not report ProxyShareNotGranted for an unconsented cross-namespace proxyRef")

	ready := gatewayCondition(t, shareConsumerNS, "share-gw", v2.ConditionReady)
	if ready != nil {
		assert.NotEqual(t, metav1.ConditionTrue, ready.Status,
			"gateway reached Ready despite an unconsented cross-namespace proxy")
	}

	// Fail-closed means no wiring, not merely a condition: nothing may have been
	// projected into the consumer namespace on the strength of an ungranted name.
	var cm corev1.ConfigMap
	err := k8sClient.Get(ctx, types.NamespacedName{
		Namespace: shareConsumerNS, Name: shareConfigMapName(),
	}, &cm)
	assert.True(t, apierrors.IsNotFound(err),
		"a CA projection exists for an ungranted reference (err=%v)", err)
}

// A tenant naming a proxy in another namespace must not learn from its own gateway's
// status whether that proxy exists: a missing proxy and an ungranted one report the
// same reason and message, with only the names that were written into the gateway
// differing.
func TestV2_ProxySharing_MissingAndUngrantedCrossNamespaceRefsReadAlike(t *testing.T) {
	const (
		holdsNS    = "v2-oracle-holds"
		emptyNS    = "v2-oracle-empty"
		consumerA  = "v2-oracle-consumer-a"
		consumerB  = "v2-oracle-consumer-b"
		poolName   = "pool"
		gatewayRef = "oracle-gw"
	)
	for _, ns := range []string{holdsNS, emptyNS, consumerA, consumerB} {
		createNamespace(t, ns)
	}
	startActionsGatewayV2Reconciler(t)

	ep := &v2.EgressProxy{ObjectMeta: metav1.ObjectMeta{Name: poolName, Namespace: holdsNS}}
	require.NoError(t, k8sClient.Create(ctx, ep))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, ep) })

	for consumer, provider := range map[string]string{consumerA: holdsNS, consumerB: emptyNS} {
		createGitHubAppSecret(t, consumer, "oracle-creds")
		ag := newV2GatewayWired(gatewayRef, consumer, "oracle-creds", "")
		ag.Spec.DefaultProxyRef = &v2.ProxyObjectRef{Name: poolName, Namespace: provider}
		require.NoError(t, k8sClient.Create(ctx, ag))
		t.Cleanup(func() { _ = k8sClient.Delete(ctx, ag) })
	}

	// What each tenant wrote is the only part allowed to differ.
	normalise := func(s, consumer, provider string) string {
		return strings.NewReplacer(consumer, "<consumer>", provider, "<provider>").Replace(s)
	}
	read := func(consumer, provider string) (reason, message string, ok bool) {
		c := gatewayCondition(t, consumer, gatewayRef, v2.ConditionDegraded)
		if c == nil || c.Status != metav1.ConditionTrue {
			return "", "", false
		}
		return c.Reason, normalise(c.Message, consumer, provider), true
	}

	var ungrantedReason, ungrantedMsg, missingReason, missingMsg string
	require.Eventually(t, func() bool {
		var okA, okB bool
		ungrantedReason, ungrantedMsg, okA = read(consumerA, holdsNS)
		missingReason, missingMsg, okB = read(consumerB, emptyNS)
		return okA && okB
	}, 30*time.Second, 250*time.Millisecond, "both gateways must report Degraded")

	assert.Equal(t, v2.ReasonProxyShareNotGranted, ungrantedReason)
	assert.Equal(t, ungrantedReason, missingReason,
		"a missing cross-namespace proxy must report the reason an ungranted one does")
	assert.Equal(t, ungrantedMsg, missingMsg,
		"a missing cross-namespace proxy must report the message an ungranted one does")
}

// Granting consent flips the same reference, and the ingress rule that admits it
// carries both selectors in one peer. The two halves are asserted together because a
// grant that produces a condition change without the NetworkPolicy is a proxy the
// consumer still cannot reach.
func TestV2_ProxySharing_GrantAdmitsConsumerAndProjectsCA(t *testing.T) {
	const providerNS = "v2-share-grant-provider"
	const consumerNS = "v2-share-grant-consumer"
	createNamespace(t, providerNS)
	createNamespace(t, consumerNS)
	startEgressProxyReconciler(t, nil)
	createGitHubAppSecret(t, consumerNS, "share-creds")

	ep := &v2.EgressProxy{
		ObjectMeta: metav1.ObjectMeta{Name: sharedProxyName, Namespace: providerNS},
		Spec: v2.EgressProxySpec{
			Sharing: &v2.ProxySharing{AllowedNamespaces: []string{consumerNS}},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, ep))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, ep) })

	ag := newV2GatewayWired("share-gw", consumerNS, "share-creds", "")
	ag.Spec.DefaultProxyRef = &v2.ProxyObjectRef{Name: sharedProxyName, Namespace: providerNS}
	require.NoError(t, k8sClient.Create(ctx, ag))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, ag) })

	// The CA lands in the consumer namespace, carrying the cert and the connection
	// facts the AGC resolves the reference from.
	cmKey := types.NamespacedName{
		Namespace: consumerNS,
		Name:      "proxy-share-" + providerNS + "-" + sharedProxyName,
	}
	var cm corev1.ConfigMap
	require.Eventually(t, func() bool {
		return k8sClient.Get(ctx, cmKey, &cm) == nil && cm.Data["ca.crt"] != ""
	}, 30*time.Second, 250*time.Millisecond, "no CA projection appeared in the granted namespace")

	assert.Equal(t, sharedProxyName+"-proxy."+providerNS+".svc.cluster.local", cm.Data["proxy-host"])
	// The consumer's AGC reads the pool's audit setting only from here; the
	// CRD defaults an unset spec.auditLogging to Off before the GMC ever sees it.
	assert.Equal(t, "Off", cm.Data["audit-logging"])
	assert.NotContains(t, cm.Data["ca.crt"], "PRIVATE KEY",
		"the projection leaked private key material into the consumer namespace")

	// The provider's ingress admits the consumer, with both selectors in one peer.
	var np networkingv1.NetworkPolicy
	require.Eventually(t, func() bool {
		return k8sClient.Get(ctx, types.NamespacedName{
			Namespace: providerNS, Name: sharedProxyName + "-proxy",
		}, &np) == nil
	}, 30*time.Second, 250*time.Millisecond)

	found := false
	for _, rule := range np.Spec.Ingress {
		for _, peer := range rule.From {
			if peer.NamespaceSelector == nil ||
				peer.NamespaceSelector.MatchLabels[corev1.LabelMetadataName] != consumerNS {
				continue
			}
			found = true
			require.Len(t, rule.From, 1,
				"the granted rule has more than one peer, so its selectors OR instead of AND")
			assert.NotNil(t, peer.PodSelector,
				"the granted peer admits every pod in the consumer namespace")
		}
	}
	assert.True(t, found, "the provider's NetworkPolicy does not admit the granted namespace")
}

// Withdrawing a grant has to revoke access, not merely stop refreshing it. The
// consumer treats the projection's presence as the grant, so a projection that
// outlives the grant is a live credential for a revoked reference.
func TestV2_ProxySharing_RevokedGrantDeletesProjection(t *testing.T) {
	const providerNS = "v2-share-revoke-provider"
	const consumerNS = "v2-share-revoke-consumer"
	createNamespace(t, providerNS)
	createNamespace(t, consumerNS)
	startEgressProxyReconciler(t, nil)
	createGitHubAppSecret(t, consumerNS, "share-creds")

	ep := &v2.EgressProxy{
		ObjectMeta: metav1.ObjectMeta{Name: sharedProxyName, Namespace: providerNS},
		Spec: v2.EgressProxySpec{
			Sharing: &v2.ProxySharing{AllowedNamespaces: []string{consumerNS}},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, ep))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, ep) })

	ag := newV2GatewayWired("share-gw", consumerNS, "share-creds", "")
	ag.Spec.DefaultProxyRef = &v2.ProxyObjectRef{Name: sharedProxyName, Namespace: providerNS}
	require.NoError(t, k8sClient.Create(ctx, ag))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, ag) })

	cmKey := types.NamespacedName{
		Namespace: consumerNS,
		Name:      "proxy-share-" + providerNS + "-" + sharedProxyName,
	}
	var cm corev1.ConfigMap
	currentKey := types.NamespacedName{Namespace: consumerNS, Name: "proxy-share." + providerNS + "." + sharedProxyName}
	require.Eventually(t, func() bool {
		return k8sClient.Get(ctx, cmKey, &cm) == nil && k8sClient.Get(ctx, currentKey, &cm) == nil
	}, 30*time.Second, 250*time.Millisecond, "no projection to revoke under both names")

	// Withdraw consent.
	require.Eventually(t, func() bool {
		var live v2.EgressProxy
		if err := k8sClient.Get(ctx, types.NamespacedName{
			Namespace: providerNS, Name: sharedProxyName,
		}, &live); err != nil {
			return false
		}
		live.Spec.Sharing = nil
		return k8sClient.Update(ctx, &live) == nil
	}, 10*time.Second, 250*time.Millisecond)

	require.Eventually(t, func() bool {
		return apierrors.IsNotFound(k8sClient.Get(ctx, cmKey, &cm)) && apierrors.IsNotFound(k8sClient.Get(ctx, currentKey, &cm))
	}, 30*time.Second, 250*time.Millisecond,
		"the CA projection outlived the grant that authorized it")

	// The provider's ingress must close again too.
	require.Eventually(t, func() bool {
		var np networkingv1.NetworkPolicy
		if err := k8sClient.Get(ctx, types.NamespacedName{
			Namespace: providerNS, Name: sharedProxyName + "-proxy",
		}, &np); err != nil {
			return false
		}
		for _, rule := range np.Spec.Ingress {
			for _, peer := range rule.From {
				if peer.NamespaceSelector != nil &&
					peer.NamespaceSelector.MatchLabels[corev1.LabelMetadataName] == consumerNS {
					return false
				}
			}
		}
		return true
	}, 30*time.Second, 250*time.Millisecond,
		"the provider still admits a namespace whose grant was withdrawn")
}

// A gateway-level defaultProxyRef to a granted pool must provision an AGC that can
// start. The pod's volumes are the observable: a Secret or ConfigMap volume
// naming an object absent from the AGC's namespace holds the pod at
// ContainerCreating, and the pool's TLS Secret exists only in the provider's.
func TestV2_ProxySharing_GatewayDefaultProxyRefWiresAGCFromProjection(t *testing.T) {
	const providerNS = "v2-share-agc-provider"
	const consumerNS = "v2-share-agc-consumer"
	createNamespace(t, providerNS)
	createNamespace(t, consumerNS)
	startEgressProxyReconciler(t, nil)
	startActionsGatewayV2Reconciler(t)
	createGitHubAppSecret(t, consumerNS, "share-creds")

	ep := &v2.EgressProxy{
		ObjectMeta: metav1.ObjectMeta{Name: sharedProxyName, Namespace: providerNS},
		Spec: v2.EgressProxySpec{
			Sharing: &v2.ProxySharing{AllowedNamespaces: []string{consumerNS}},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, ep))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, ep) })

	ag := newV2GatewayWired("share-gw", consumerNS, "share-creds", "")
	ag.Spec.DefaultProxyRef = &v2.ProxyObjectRef{Name: sharedProxyName, Namespace: providerNS}
	require.NoError(t, k8sClient.Create(ctx, ag))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, ag) })

	var dep appsv1.Deployment
	require.Eventually(t, func() bool {
		return k8sClient.Get(ctx, types.NamespacedName{Namespace: consumerNS, Name: "share-gw-agc"}, &dep) == nil
	}, 60*time.Second, 250*time.Millisecond, "AGC Deployment was not created")

	proxyAddr := "https://" + sharedProxyName + "-proxy." + providerNS + ".svc.cluster.local:8080"
	assert.Equal(t, proxyAddr, envValue(&dep, "HTTPS_PROXY"), "the AGC dials the pool in the provider's namespace")
	assert.Equal(t, proxyAddr, envValue(&dep, "HTTP_PROXY"))
	assert.Empty(t, envValue(&dep, "PROXY_TLS_SECRET_NAME"),
		"the AGC was handed a Secret name that resolves only in the provider's namespace")

	var caVolume *corev1.Volume
	for i := range dep.Spec.Template.Spec.Volumes {
		v := &dep.Spec.Template.Spec.Volumes[i]
		if v.Name == "proxy-ca" {
			caVolume = v
		}
		var err error
		switch {
		case v.Secret != nil:
			err = k8sClient.Get(ctx, types.NamespacedName{Namespace: consumerNS, Name: v.Secret.SecretName}, &corev1.Secret{})
		case v.ConfigMap != nil:
			err = k8sClient.Get(ctx, types.NamespacedName{Namespace: consumerNS, Name: v.ConfigMap.Name}, &corev1.ConfigMap{})
		default:
			continue
		}
		assert.NoError(t, err, "AGC volume %q names an object absent from namespace %q, so the pod cannot start", v.Name, consumerNS)
	}
	require.NotNil(t, caVolume, "the proxied AGC mounts no proxy CA")
	require.NotNil(t, caVolume.ConfigMap, "the proxy CA must come from the share projection")
	assert.Equal(t, shareConfigMapNameFor(providerNS), caVolume.ConfigMap.Name)
	assert.Equal(t, []corev1.KeyToPath{{Key: "ca.crt", Path: "tls.crt"}}, caVolume.ConfigMap.Items,
		"the AGC reads the proxy CA from tls.crt under its fixed mount")
}

// Until the projection exists, the AGC is not provisioned: its CA volume would name
// a ConfigMap that is not there, which is the same wedge with a different object.
func TestV2_ProxySharing_GatewayDefaultProxyRefWaitsForProjection(t *testing.T) {
	const providerNS = "v2-share-wait-provider"
	const consumerNS = "v2-share-wait-consumer"
	createNamespace(t, providerNS)
	createNamespace(t, consumerNS)
	// No EgressProxy reconciler: nothing projects the share.
	startActionsGatewayV2Reconciler(t)
	createGitHubAppSecret(t, consumerNS, "share-creds")

	ep := &v2.EgressProxy{
		ObjectMeta: metav1.ObjectMeta{Name: sharedProxyName, Namespace: providerNS},
		Spec: v2.EgressProxySpec{
			Sharing: &v2.ProxySharing{AllowedNamespaces: []string{consumerNS}},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, ep))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, ep) })

	ag := newV2GatewayWired("share-gw", consumerNS, "share-creds", "")
	ag.Spec.DefaultProxyRef = &v2.ProxyObjectRef{Name: sharedProxyName, Namespace: providerNS}
	require.NoError(t, k8sClient.Create(ctx, ag))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, ag) })

	require.Eventually(t, func() bool {
		c := gatewayCondition(t, consumerNS, "share-gw", v2.ConditionDegraded)
		return c != nil && c.Reason == v2.ReasonProxyShareNotGranted
	}, 30*time.Second, 250*time.Millisecond,
		"gateway did not fail closed while its proxy's share projection is absent")
	err := k8sClient.Get(ctx, types.NamespacedName{Namespace: consumerNS, Name: "share-gw-agc"}, &appsv1.Deployment{})
	assert.True(t, apierrors.IsNotFound(err), "an AGC was provisioned with no projection to mount (err=%v)", err)
}

func shareConfigMapNameFor(providerNS string) string {
	return "proxy-share-" + providerNS + "-" + sharedProxyName
}

// agcProxyCA returns the ConfigMap a gateway's AGC mounts its proxy CA from, or "".
func agcProxyCA(ns, gateway string) (configMap string, dep *appsv1.Deployment) {
	dep = &appsv1.Deployment{}
	if k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: gateway + "-agc"}, dep) != nil {
		return "", nil
	}
	for _, v := range dep.Spec.Template.Spec.Volumes {
		if v.Name == "proxy-ca" && v.ConfigMap != nil {
			return v.ConfigMap.Name, dep
		}
	}
	return "", dep
}

// An upgraded GMC finds the share under the legacy name alone. The gateway must resolve
// through it before the pool's reconcile writes the current name and stay on it after,
// and the legacy share must be kept refreshed for an AGC that reads no other.
func TestV2_ProxySharing_UpgradeFromTheLegacyNameKeepsTheReferenceResolved(t *testing.T) {
	const providerNS = "v2-share-upgrade-provider"
	const consumerNS = "v2-share-upgrade-consumer"
	createNamespace(t, providerNS)
	createNamespace(t, consumerNS)
	createGitHubAppSecret(t, consumerNS, "share-creds")

	ep := &v2.EgressProxy{
		ObjectMeta: metav1.ObjectMeta{Name: sharedProxyName, Namespace: providerNS},
		Spec:       v2.EgressProxySpec{Sharing: &v2.ProxySharing{AllowedNamespaces: []string{consumerNS}}},
	}
	require.NoError(t, k8sClient.Create(ctx, ep))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, ep) })
	legacyKey := types.NamespacedName{Namespace: consumerNS, Name: shareConfigMapNameFor(providerNS)}
	require.NoError(t, k8sClient.Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: legacyKey.Namespace, Name: legacyKey.Name, Labels: map[string]string{
			"actions-gateway/proxy-share":     "true",
			"actions-gateway/proxy-namespace": providerNS,
			"actions-gateway/proxy-name":      sharedProxyName,
		}},
		Data: map[string]string{
			"ca.crt": "written by the v2.2 GMC", "proxy-host": sharedProxyName + "-proxy." + providerNS + ".svc.cluster.local",
			"proxy-port": "8080", "proxy-namespace": providerNS, "proxy-name": sharedProxyName,
		},
	}))

	startActionsGatewayV2Reconciler(t)
	ag := newV2GatewayWired("share-gw", consumerNS, "share-creds", "")
	ag.Spec.DefaultProxyRef = &v2.ProxyObjectRef{Name: sharedProxyName, Namespace: providerNS}
	require.NoError(t, k8sClient.Create(ctx, ag))
	t.Cleanup(func() { _ = k8sClient.Delete(ctx, ag) })
	require.Eventually(t, func() bool {
		ca, _ := agcProxyCA(consumerNS, "share-gw")
		return ca == legacyKey.Name
	}, 30*time.Second, 250*time.Millisecond, "the gateway did not resolve through the legacy share")

	startEgressProxyReconciler(t, nil)
	var legacy, current corev1.ConfigMap
	require.Eventually(t, func() bool {
		return k8sClient.Get(ctx, types.NamespacedName{Namespace: consumerNS, Name: "proxy-share." + providerNS + "." + sharedProxyName}, &current) == nil
	}, 30*time.Second, 250*time.Millisecond, "the pool was not projected under its current name")
	require.NoError(t, k8sClient.Get(ctx, legacyKey, &legacy))
	assert.Equal(t, legacyKey.Name, current.Data["legacy-name"])
	delete(current.Data, "legacy-name")
	assert.Equal(t, current.Data, legacy.Data, "both shares carry the same facts, freshly written")

	require.Eventually(t, func() bool {
		var live v2.ActionsGateway
		if k8sClient.Get(ctx, types.NamespacedName{Namespace: consumerNS, Name: "share-gw"}, &live) != nil {
			return false
		}
		live.Spec.LogLevel = "debug"
		return k8sClient.Update(ctx, &live) == nil
	}, 10*time.Second, 250*time.Millisecond)
	require.Eventually(t, func() bool {
		_, dep := agcProxyCA(consumerNS, "share-gw")
		return dep != nil && envValue(dep, "LOG_LEVEL") == "debug"
	}, 30*time.Second, 250*time.Millisecond, "the gateway was not reconciled after the pool")
	ca, _ := agcProxyCA(consumerNS, "share-gw")
	assert.Equal(t, legacyKey.Name, ca, "moving the mount would roll the AGC a second time")
	if c := gatewayCondition(t, consumerNS, "share-gw", v2.ConditionDegraded); c != nil {
		assert.NotEqual(t, metav1.ConditionTrue, c.Status, "%s: %s", c.Reason, c.Message)
	}
}

// Two pools whose namespace and name join to one string derive one legacy name. Both
// gateways referencing them from one namespace must be wired, each to its own pool, and
// withdrawing one grant must leave the other's share alone.
func TestV2_ProxySharing_PoolsWithOneLegacyNameBothResolve(t *testing.T) {
	const consumerNS = "v2-share-collide-consumer"
	pools := map[string]types.NamespacedName{
		"gw-one": {Namespace: "v2-share-collide-a-b", Name: "c"},
		"gw-two": {Namespace: "v2-share-collide-a", Name: "b-c"},
	}
	const legacyName = "proxy-share-v2-share-collide-a-b-c"
	createNamespace(t, consumerNS)
	createGitHubAppSecret(t, consumerNS, "share-creds")
	startEgressProxyReconciler(t, nil)
	startActionsGatewayV2Reconciler(t)
	for gw, pool := range pools {
		createNamespace(t, pool.Namespace)
		ep := &v2.EgressProxy{
			ObjectMeta: metav1.ObjectMeta{Name: pool.Name, Namespace: pool.Namespace},
			Spec:       v2.EgressProxySpec{Sharing: &v2.ProxySharing{AllowedNamespaces: []string{consumerNS}}},
		}
		require.NoError(t, k8sClient.Create(ctx, ep))
		t.Cleanup(func() { _ = k8sClient.Delete(ctx, ep) })
		ag := newV2GatewayWired(gw, consumerNS, "share-creds", "")
		ag.Spec.DefaultProxyRef = &v2.ProxyObjectRef{Name: pool.Name, Namespace: pool.Namespace}
		require.NoError(t, k8sClient.Create(ctx, ag))
		t.Cleanup(func() { _ = k8sClient.Delete(ctx, ag) })
	}

	for gw, pool := range pools {
		var ca string
		var dep *appsv1.Deployment
		require.Eventually(t, func() bool {
			ca, dep = agcProxyCA(consumerNS, gw)
			return ca != ""
		}, 60*time.Second, 250*time.Millisecond, "%s, on pool %s, was never provisioned", gw, pool)
		assert.Equal(t, "https://"+pool.Name+"-proxy."+pool.Namespace+".svc.cluster.local:8080", envValue(dep, "HTTPS_PROXY"))
		var share corev1.ConfigMap
		require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Namespace: consumerNS, Name: ca}, &share))
		assert.Equal(t, pool.Namespace+"/"+pool.Name, share.Data["proxy-namespace"]+"/"+share.Data["proxy-name"], "%s mounts another pool's CA", gw)
	}

	var legacy corev1.ConfigMap
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Namespace: consumerNS, Name: legacyName}, &legacy))
	holder := types.NamespacedName{Namespace: legacy.Data["proxy-namespace"], Name: legacy.Data["proxy-name"]}
	for _, pool := range pools {
		if pool == holder {
			continue
		}
		require.Eventually(t, func() bool {
			var live v2.EgressProxy
			if k8sClient.Get(ctx, pool, &live) != nil {
				return false
			}
			live.Spec.Sharing = nil
			return k8sClient.Update(ctx, &live) == nil
		}, 10*time.Second, 250*time.Millisecond)
		require.Eventually(t, func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: consumerNS, Name: "proxy-share." + pool.Namespace + "." + pool.Name}, &corev1.ConfigMap{}))
		}, 30*time.Second, 250*time.Millisecond, "the revoked pool's share survived")
	}
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Namespace: consumerNS, Name: legacyName}, &legacy))
	assert.Equal(t, holder, types.NamespacedName{Namespace: legacy.Data["proxy-namespace"], Name: legacy.Data["proxy-name"]})
}
