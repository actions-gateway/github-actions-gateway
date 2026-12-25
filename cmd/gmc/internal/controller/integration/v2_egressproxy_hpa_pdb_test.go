//go:build integration

package integration_test

import (
	"context"
	"testing"
	"time"

	v2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// TestV2_EgressProxy_HPABoundsFollowTheSpec pins applyHPA's update path: changing an
// existing pool's minReplicas and maxReplicas patches the live HPA's bounds.
// TestV2_EgressProxy_ReconcilerPreservesHPAScaleOut reads them only at create. v1's
// clamp twin has no v2 counterpart, because the EgressProxy CRD rejects
// minReplicas > maxReplicas at admission.
func TestV2_EgressProxy_HPABoundsFollowTheSpec(t *testing.T) {
	const ns = "v2-ep-hpa-bounds"
	createNamespace(t, ns)
	ep := newV2EgressProxyObject(egressProxyName, ns)
	ep.Spec.MinReplicas, ep.Spec.MaxReplicas = ptr32(2), ptr32(6)
	require.NoError(t, k8sClient.Create(ctx, ep))
	t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), ep) })
	startEgressProxyReconciler(t, nil)

	key := types.NamespacedName{Namespace: ns, Name: proxyChildName(egressProxyName)}
	bounds := func(minR, maxR int32) func() bool {
		return func() bool {
			var hpa autoscalingv2.HorizontalPodAutoscaler
			return k8sClient.Get(ctx, key, &hpa) == nil &&
				hpa.Spec.MinReplicas != nil && *hpa.Spec.MinReplicas == minR && hpa.Spec.MaxReplicas == maxR
		}
	}
	require.Eventually(t, bounds(2, 6), 15*time.Second, 100*time.Millisecond, "the HPA should start at 2..6")

	require.Eventually(t, func() bool {
		var live v2.EgressProxy
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: egressProxyName}, &live); err != nil {
			return false
		}
		live.Spec.MinReplicas, live.Spec.MaxReplicas = ptr32(3), ptr32(8)
		return k8sClient.Update(ctx, &live) == nil
	}, 5*time.Second, 50*time.Millisecond, "update the EgressProxy bounds")
	require.Eventually(t, bounds(3, 8), 15*time.Second, 100*time.Millisecond, "the HPA should follow the spec to 3..8")
}

// TestV2_EgressProxy_PDBDriftIsPatchedBack pins applyPDB's update path: the
// reconciler owns the pool's PDB spec, so an out-of-band edit is reverted.
func TestV2_EgressProxy_PDBDriftIsPatchedBack(t *testing.T) {
	const ns = "v2-ep-pdb-drift"
	createNamespace(t, ns)
	ep := newV2EgressProxyObject(egressProxyName, ns)
	require.NoError(t, k8sClient.Create(ctx, ep))
	t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), ep) })
	startEgressProxyReconciler(t, nil)

	key := types.NamespacedName{Namespace: ns, Name: proxyChildName(egressProxyName)}
	minAvailable := func(want int32) func() bool {
		return func() bool {
			var pdb policyv1.PodDisruptionBudget
			return k8sClient.Get(ctx, key, &pdb) == nil && pdb.Spec.MinAvailable != nil && pdb.Spec.MinAvailable.IntVal == want
		}
	}
	require.Eventually(t, minAvailable(1), 15*time.Second, 100*time.Millisecond, "the PDB should keep one replica available")

	require.Eventually(t, func() bool {
		var pdb policyv1.PodDisruptionBudget
		if err := k8sClient.Get(ctx, key, &pdb); err != nil {
			return false
		}
		zero := intstr.FromInt32(0)
		pdb.Spec.MinAvailable = &zero
		return k8sClient.Update(ctx, &pdb) == nil
	}, 5*time.Second, 50*time.Millisecond, "drift the PDB out of band")
	require.Eventually(t, minAvailable(1), 15*time.Second, 100*time.Millisecond, "the reconciler should patch the PDB back")
}

// TestV2_EgressProxy_PDBFollowsThePoolSize: minAvailable 1 on a pool of one allows no
// eviction, which hangs a node drain, so the budget changes shape with the live size.
func TestV2_EgressProxy_PDBFollowsThePoolSize(t *testing.T) {
	const ns = "v2-ep-pdb-size"
	createNamespace(t, ns)
	ep := newV2EgressProxyObject(egressProxyName, ns)
	ep.Spec.MinReplicas = ptr32(1)
	require.NoError(t, k8sClient.Create(ctx, ep))
	t.Cleanup(func() { _ = k8sClient.Delete(context.Background(), ep) })
	startEgressProxyReconciler(t, nil)

	key := types.NamespacedName{Namespace: ns, Name: proxyChildName(egressProxyName)}
	one := intstr.FromInt32(1)
	requireBudget := func(minAvailable, maxUnavailable *intstr.IntOrString, msg string) {
		t.Helper()
		require.Eventually(t, func() bool {
			var pdb policyv1.PodDisruptionBudget
			return k8sClient.Get(ctx, key, &pdb) == nil &&
				equality.Semantic.DeepEqual(pdb.Spec.MinAvailable, minAvailable) &&
				equality.Semantic.DeepEqual(pdb.Spec.MaxUnavailable, maxUnavailable)
		}, 15*time.Second, 100*time.Millisecond, msg)
	}
	scale := func(n int32) {
		t.Helper()
		require.Eventually(t, func() bool {
			var dep appsv1.Deployment
			if k8sClient.Get(ctx, key, &dep) != nil {
				return false
			}
			dep.Spec.Replicas = &n
			return k8sClient.Update(ctx, &dep) == nil
		}, 5*time.Second, 50*time.Millisecond, "scale the pool to %d", n)
	}

	requireBudget(nil, &one, "a lone proxy should be evictable")
	scale(3)
	requireBudget(&one, nil, "a pool of three should keep one available")
	scale(1)
	requireBudget(nil, &one, "a pool scaled back to one should be evictable again")
}
