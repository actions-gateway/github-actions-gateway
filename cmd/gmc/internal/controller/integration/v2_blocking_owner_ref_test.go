//go:build integration

package integration_test

import (
	"context"
	"testing"
	"time"

	v2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// revokeGMCSecretDelete drops the extra writes installTenantResourceGuard leaves the
// GMC ServiceAccount holding for the rest of the suite, among them the delete on Secrets
// that the chart does not ship. The next installTenantResourceGuard call restores them.
func revokeGMCSecretDelete(t *testing.T) {
	t.Helper()
	extra := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "test-gmc-tenant-writes"}}
	require.NoError(t, client.IgnoreNotFound(k8sClient.Delete(ctx, extra)))
	gmc, err := client.New(gmcServiceAccountConfig(), client.Options{Scheme: testScheme})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		review := &authorizationv1.SelfSubjectAccessReview{Spec: authorizationv1.SelfSubjectAccessReviewSpec{
			ResourceAttributes: &authorizationv1.ResourceAttributes{Verb: "delete", Resource: "secrets"},
		}}
		return gmc.Create(ctx, review) == nil && !review.Status.Allowed
	}, 10*time.Second, 50*time.Millisecond, "the GMC must hold no delete on Secrets, as shipped")
}

// The suite's apiserver runs OwnerReferencesPermissionEnforcement, which refuses a
// blocking owner reference from a writer without update on the owner's finalizers.
// The GMC holds no such grant on egressproxies.
func TestGMC_OwnerReferenceEnforcement_ProvisionsAnEgressProxyPool(t *testing.T) {
	installGMCShippedRBAC(t)
	revokeGMCSecretDelete(t)

	const ns = "owner-ref-enforcement"
	createNamespaceWithLabels(t, ns, map[string]string{v2.TenantNamespaceMarkerLabel: v2.TenantNamespaceMarkerValue})
	ep := newV2EgressProxyObject(egressProxyName, ns)
	require.NoError(t, k8sClient.Create(ctx, ep))
	t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), ep) })

	startGMCAsServiceAccount(t)

	proxy := proxyChildName(egressProxyName)
	for _, tt := range []struct {
		name string
		obj  client.Object
	}{
		{proxy, &policyv1.PodDisruptionBudget{}}, // last applied, so the wait is on this one
		{proxy, &appsv1.Deployment{}},
		{proxy, &corev1.Service{}},
		{proxy, &autoscalingv2.HorizontalPodAutoscaler{}},
		{proxy, &networkingv1.NetworkPolicy{}},
		{proxyTLSName(egressProxyName), &corev1.Secret{}},
	} {
		require.Eventually(t, func() bool {
			return k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: tt.name}, tt.obj) == nil
		}, 20*time.Second, 100*time.Millisecond, "%T %s should be created", tt.obj, tt.name)
		ref := metav1.GetControllerOf(tt.obj)
		require.NotNil(t, ref, "%T %s must keep its controller reference", tt.obj, tt.name)
		assert.False(t, ref.BlockOwnerDeletion != nil && *ref.BlockOwnerDeletion, "%T %s must not block its owner's deletion", tt.obj, tt.name)
	}
}

// A Secret written by an earlier GMC carries a blocking reference. Changing it would
// need delete on Secrets, which the GMC does not hold, so a reissue must keep it.
func TestGMC_OwnerReferenceEnforcement_ReissuesASecretWithABlockingReference(t *testing.T) {
	installGMCShippedRBAC(t)
	revokeGMCSecretDelete(t)

	const ns = "owner-ref-blocking-secret"
	createNamespaceWithLabels(t, ns, map[string]string{v2.TenantNamespaceMarkerLabel: v2.TenantNamespaceMarkerValue})
	ep := newV2EgressProxyObject(egressProxyName, ns)
	require.NoError(t, k8sClient.Create(ctx, ep))
	t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), ep) })

	ref := metav1.NewControllerRef(ep, v2.GroupVersion.WithKind("EgressProxy"))
	require.True(t, *ref.BlockOwnerDeletion)
	unusable := []byte("not a certificate")
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: proxyTLSName(egressProxyName), Namespace: ns, OwnerReferences: []metav1.OwnerReference{*ref}},
		Type:       corev1.SecretTypeTLS,
		Data:       map[string][]byte{corev1.TLSCertKey: unusable, corev1.TLSPrivateKeyKey: unusable},
	}
	require.NoError(t, k8sClient.Create(ctx, secret))

	startGMCAsServiceAccount(t)

	require.Eventually(t, func() bool {
		var got corev1.Secret
		return k8sClient.Get(ctx, client.ObjectKeyFromObject(secret), &got) == nil &&
			string(got.Data[corev1.TLSCertKey]) != string(unusable)
	}, 20*time.Second, 100*time.Millisecond, "the GMC should reissue the unusable certificate")
}
