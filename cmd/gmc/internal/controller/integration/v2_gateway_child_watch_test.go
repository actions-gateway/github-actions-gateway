//go:build integration

package integration_test

import (
	"context"
	"maps"
	"net"
	"testing"
	"time"

	v2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/actions-gateway/github-actions-gateway/gmc/internal/controller"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// TestV2_ActionsGateway_RestoresAChildRemovedOutOfBand deletes each child of a Ready
// gateway with the resync at 10h, so only a watch on that child can bring it back.
func TestV2_ActionsGateway_RestoresAChildRemovedOutOfBand(t *testing.T) {
	const ns = "v2-ag-child-watch"
	createNamespaceWithLabels(t, ns, map[string]string{v2.SecurityProfileLabel: v2.SecurityProfileRestricted})
	createGitHubAppSecret(t, ns, "github-app")

	_, cidr, _ := net.ParseCIDR("140.82.112.0/20")
	ipCache := &controller.IPRangeCache{}
	ipCache.Set([]net.IPNet{*cidr})
	ipCache.MarkRefreshed(time.Now())

	clusterBinding := "agc-clusterrunnertemplate-reader." + ns + ".gw"
	ag := newV2GatewayWired("gw", ns, "github-app", "")
	require.NoError(t, k8sClient.Create(ctx, ag))
	t.Cleanup(func() {
		_ = k8sClient.Delete(context.Background(), ag)
		_ = k8sClient.Delete(context.Background(), &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: clusterBinding}})
	})
	count, _ := startCountingV2Reconcilers(t, ipCache, 10*time.Hour)

	// A Ready gateway has no 15s requeue, which would otherwise restore a child too.
	require.Eventually(t, func() bool {
		var dep appsv1.Deployment
		if k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "gw-agc"}, &dep) != nil {
			return false
		}
		dep.Status.Replicas, dep.Status.ReadyReplicas = 1, 1
		return k8sClient.Status().Update(ctx, &dep) == nil
	}, 20*time.Second, 100*time.Millisecond, "mark the AGC Deployment ready")
	require.Eventually(t, func() bool {
		var got v2.ActionsGateway
		return k8sClient.Get(ctx, client.ObjectKeyFromObject(ag), &got) == nil && meta.IsStatusConditionTrue(got.Status.Conditions, v2.ConditionReady)
	}, 20*time.Second, 100*time.Millisecond, "the gateway should turn Ready")

	// Also the proof that no watch feeds the reconciler its own writes.
	waitQuiet := func(t *testing.T) {
		t.Helper()
		last, since := count.startedIn(ns), time.Now()
		require.Eventually(t, func() bool {
			if n := count.startedIn(ns); n != last {
				last, since = n, time.Now()
			}
			return time.Since(since) >= 1500*time.Millisecond
		}, 20*time.Second, 50*time.Millisecond, "gateway reconciles never went quiet")
	}

	for _, tt := range []struct {
		label, namespace, name string
		obj                    client.Object
	}{
		{"workload NetworkPolicy", ns, "gw-workload", &networkingv1.NetworkPolicy{}},
		{"direct-egress NetworkPolicy", ns, "gw-workload-direct", &networkingv1.NetworkPolicy{}},
		{"AGC NetworkPolicy", ns, "gw-agc", &networkingv1.NetworkPolicy{}},
		{"AGC RoleBinding", ns, "gw-agc", &rbacv1.RoleBinding{}},
		{"ClusterRunnerTemplate reader binding", "", clusterBinding, &rbacv1.ClusterRoleBinding{}},
		{"AGC ServiceAccount", ns, "gw-agc", &corev1.ServiceAccount{}},
		{"worker ServiceAccount", ns, "gw-worker", &corev1.ServiceAccount{}},
		{"AGC Service", ns, "gw-agc", &corev1.Service{}},
	} {
		t.Run(tt.label, func(t *testing.T) {
			waitQuiet(t)
			key := types.NamespacedName{Namespace: tt.namespace, Name: tt.name}
			require.NoError(t, k8sClient.Get(ctx, key, tt.obj))
			deleted := tt.obj.GetUID()
			require.NoError(t, k8sClient.Delete(ctx, tt.obj))
			require.Eventually(t, func() bool {
				return k8sClient.Get(ctx, key, tt.obj) == nil && tt.obj.GetUID() != deleted
			}, 10*time.Second, 50*time.Millisecond, "the deleted %s should be recreated", tt.label)
		})
	}

	t.Run("widened workload NetworkPolicy", func(t *testing.T) {
		waitQuiet(t)
		key := types.NamespacedName{Namespace: ns, Name: "gw-workload"}
		var np networkingv1.NetworkPolicy
		require.NoError(t, k8sClient.Get(ctx, key, &np))
		want := np.Spec.DeepCopy()
		np.Spec.Egress = append(np.Spec.Egress, networkingv1.NetworkPolicyEgressRule{})
		require.NoError(t, k8sClient.Update(ctx, &np))
		require.Eventually(t, func() bool {
			var got networkingv1.NetworkPolicy
			return k8sClient.Get(ctx, key, &got) == nil && len(got.Spec.Egress) == len(want.Egress)
		}, 10*time.Second, 50*time.Millisecond, "an allow-all egress rule added by hand should be reverted")
	})

	t.Run("workload NetworkPolicy stripped of its labels", func(t *testing.T) {
		waitQuiet(t)
		key := types.NamespacedName{Namespace: ns, Name: "gw-workload"}
		var np networkingv1.NetworkPolicy
		require.NoError(t, k8sClient.Get(ctx, key, &np))
		want := np.Labels
		require.NotEmpty(t, want)
		np.Labels = nil
		require.NoError(t, k8sClient.Update(ctx, &np))
		require.Eventually(t, func() bool {
			var got networkingv1.NetworkPolicy
			return k8sClient.Get(ctx, key, &got) == nil && maps.Equal(got.Labels, want)
		}, 10*time.Second, 50*time.Millisecond, "the managed labels should be restored")
	})
}
