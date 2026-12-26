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
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// A deleted pool's share and attribution projections carry no owner reference, so
// garbage collection never reaches them, and a consumer left holding one keeps a
// client private key for a pool that no longer exists.

type projectedPool struct {
	pool     *v2.EgressProxy
	gateway  *v2.ActionsGateway
	consumer string
	attrKey  types.NamespacedName
}

// newProjectedPool provisions a shared, attributing pool with one consumer and
// waits until that consumer holds its share, port and client certificate.
func newProjectedPool(t *testing.T, prefix string) (*projectedPool, context.CancelFunc, <-chan struct{}) {
	t.Helper()
	installGMCShippedRBAC(t)
	providerNS, consumerNS := prefix+"-provider", prefix+"-consumer"
	marker := map[string]string{v2.TenantNamespaceMarkerLabel: v2.TenantNamespaceMarkerValue}
	createNamespaceWithLabels(t, providerNS, marker)
	createNamespaceWithLabels(t, consumerNS, marker)

	ep := &v2.EgressProxy{
		ObjectMeta: metav1.ObjectMeta{Name: "gone-pool", Namespace: providerNS},
		Spec: v2.EgressProxySpec{
			FailureAttribution: "PerConsumerPort",
			Sharing:            &v2.ProxySharing{AllowedNamespaces: []string{consumerNS}},
		},
	}
	require.NoError(t, k8sClient.Create(ctx, ep))
	t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), ep) })
	ag := newV2GatewayWired("gone-gw", consumerNS, "gone-creds", "")
	ag.Spec.DefaultProxyRef = &v2.ProxyObjectRef{Name: "gone-pool", Namespace: providerNS}
	ag.Spec.ProxyFailureAttribution = "PerJob"
	require.NoError(t, k8sClient.Create(ctx, ag))
	t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), ag) })

	cancel, done := startEgressProxyAsServiceAccount(t)
	depKey := types.NamespacedName{Namespace: providerNS, Name: "gone-pool-proxy"}
	shareKey := types.NamespacedName{Namespace: consumerNS, Name: "proxy-share-" + providerNS + "-gone-pool"}
	p := &projectedPool{
		pool: ep, gateway: ag, consumer: consumerNS,
		attrKey: types.NamespacedName{Namespace: consumerNS, Name: "proxy-attribution-" + providerNS + "-gone-pool"},
	}
	require.Eventually(t, func() bool {
		markPoolRolledOut(t, depKey)
		var s corev1.Secret
		return k8sClient.Get(ctx, shareKey, &corev1.ConfigMap{}) == nil &&
			k8sClient.Get(ctx, p.attrKey, &corev1.ConfigMap{}) == nil &&
			k8sClient.Get(ctx, p.attrKey, &s) == nil && len(s.Data[corev1.TLSPrivateKeyKey]) > 0
	}, 30*time.Second, 250*time.Millisecond, "the consumer never received its share, port and client certificate")
	return p, cancel, done
}

func deleteAndWait(t *testing.T, obj client.Object) {
	t.Helper()
	require.NoError(t, k8sClient.Delete(ctx, obj))
	require.Eventually(t, func() bool {
		return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj.DeepCopyObject().(client.Object)))
	}, 10*time.Second, 250*time.Millisecond, "%s was not deleted", obj.GetName())
}

// collectOwnedGarbage deletes what owner in ns owns, as the garbage collector
// envtest lacks would. A surviving child would requeue its deleted owner on start.
func collectOwnedGarbage(t *testing.T, ns string, owner types.UID) {
	t.Helper()
	lists := []client.ObjectList{
		&appsv1.DeploymentList{}, &corev1.ServiceList{}, &corev1.SecretList{},
		&autoscalingv2.HorizontalPodAutoscalerList{}, &policyv1.PodDisruptionBudgetList{},
		&networkingv1.NetworkPolicyList{},
	}
	for _, list := range lists {
		require.NoError(t, k8sClient.List(ctx, list, client.InNamespace(ns)))
		require.NoError(t, meta.EachListItem(list, func(o runtime.Object) error {
			obj := o.(client.Object)
			for _, ref := range obj.GetOwnerReferences() {
				if ref.UID == owner {
					return client.IgnoreNotFound(k8sClient.Delete(ctx, obj))
				}
			}
			return nil
		}))
	}
}

// projections lists what the consumer holds for the pool by the proxy-identifying
// labels: the ConfigMaps by name, and the Secrets still holding a private key.
func (p *projectedPool) projections(t require.TestingT) (configMaps, keyed []string) {
	poolLabels := client.MatchingLabels{
		"actions-gateway/proxy-namespace": p.pool.Namespace,
		"actions-gateway/proxy-name":      p.pool.Name,
	}
	var cms corev1.ConfigMapList
	require.NoError(t, k8sClient.List(ctx, &cms, client.InNamespace(p.consumer), poolLabels))
	for _, cm := range cms.Items {
		configMaps = append(configMaps, cm.Name)
	}
	var secrets corev1.SecretList
	require.NoError(t, k8sClient.List(ctx, &secrets, client.InNamespace(p.consumer), poolLabels))
	for _, s := range secrets.Items {
		if len(s.Data[corev1.TLSPrivateKeyKey]) > 0 {
			keyed = append(keyed, s.Name)
		}
	}
	return configMaps, keyed
}

// requireProjected is the control for requireWithdrawn: the same selector finds the
// ConfigMaps and keyed Secrets, each under both its names, before the delete.
func (p *projectedPool) requireProjected(t *testing.T) {
	t.Helper()
	currentAttr := "proxy-attribution." + p.pool.Namespace + "." + p.pool.Name
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		configMaps, keyed := p.projections(c)
		assert.Len(c, configMaps, 4, "the selector must find the share and attribution ConfigMaps")
		assert.ElementsMatch(c, []string{p.attrKey.Name, currentAttr}, keyed, "the selector must find the attribution Secrets")
	}, 30*time.Second, 250*time.Millisecond)
}

func (p *projectedPool) requireWithdrawn(t *testing.T) {
	t.Helper()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		configMaps, keyed := p.projections(c)
		assert.Empty(c, configMaps, "the deleted pool's ConfigMaps stayed in the consumer namespace")
		assert.Empty(c, keyed, "the consumer kept the deleted pool's client private key")
	}, 30*time.Second, 250*time.Millisecond)
}

func TestV2_EgressProxy_DeleteWithdrawsConsumerProjections(t *testing.T) {
	p, _, _ := newProjectedPool(t, "v2-ep-delete")
	p.requireProjected(t)
	deleteAndWait(t, p.pool)
	p.requireWithdrawn(t)
}

// With the GMC down, no delete event arrives, and once the last referrer is gone
// too nothing else names the pool when the GMC comes back.
func TestV2_EgressProxy_DeletedWhileGMCDownWithdrawsOnStart(t *testing.T) {
	p, cancel, done := newProjectedPool(t, "v2-ep-delete-down")
	p.requireProjected(t)
	cancel()
	<-done
	deleteAndWait(t, p.gateway)
	var live v2.EgressProxy
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(p.pool), &live))
	deleteAndWait(t, p.pool)
	collectOwnedGarbage(t, live.Namespace, live.UID)

	startEgressProxyAsServiceAccount(t)
	p.requireWithdrawn(t)
}

// A finalizer another controller holds keeps the pool readable while it is being
// deleted, which the not-found path never sees.
func TestV2_EgressProxy_DeletingPoolWithdrawsConsumerProjections(t *testing.T) {
	p, _, _ := newProjectedPool(t, "v2-ep-deleting")
	p.requireProjected(t)
	const hold = "test.actions-gateway.com/hold"
	require.Eventually(t, func() bool {
		var live v2.EgressProxy
		if k8sClient.Get(ctx, client.ObjectKeyFromObject(p.pool), &live) != nil {
			return false
		}
		live.Finalizers = append(live.Finalizers, hold)
		return k8sClient.Update(ctx, &live) == nil
	}, 10*time.Second, 250*time.Millisecond)
	t.Cleanup(func() {
		var live v2.EgressProxy
		if k8sClient.Get(context.Background(), client.ObjectKeyFromObject(p.pool), &live) == nil {
			live.Finalizers = nil
			_ = k8sClient.Update(context.Background(), &live)
		}
	})

	require.NoError(t, k8sClient.Delete(ctx, p.pool))
	var deleting v2.EgressProxy
	require.NoError(t, k8sClient.Get(ctx, client.ObjectKeyFromObject(p.pool), &deleting))
	require.False(t, deleting.DeletionTimestamp.IsZero(), "the held pool must still exist, being deleted")
	p.requireWithdrawn(t)
}
