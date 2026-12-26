//go:build integration

package integration_test

import (
	"math"
	"testing"
	"time"

	v2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
)

// TestV2_EgressProxy_TargetCPUWarning: the webhook's warning agrees with what the API
// server does to the pool's HPA. A target below 1 is admitted with a warning and goes
// Degraded, a target far above 100 is applied silently, and with managedAutoscaling
// false a 0 is unused, so the pool reconciles without a warning.
func TestV2_EgressProxy_TargetCPUWarning(t *testing.T) {
	const ns = "v2-ep-target-cpu"
	createNamespace(t, ns)
	startEgressProxyReconciler(t, nil)
	c, warnings := newWarningClient(t)

	create := func(name string, target int32, managed bool) []string {
		t.Helper()
		ep := newV2EgressProxyObject(name, ns)
		ep.Spec.TargetCPUUtilizationPercentage, ep.Spec.ManagedAutoscaling = &target, &managed
		require.NoError(t, c.Create(ctx, ep), "a warning must never refuse the write")
		t.Cleanup(func() { _ = k8sClient.Delete(ctx, ep) })
		return warnings.take()
	}
	requireDegraded := func(name, wantStatus, wantMessage string) {
		t.Helper()
		require.Eventually(t, func() bool {
			var ep v2.EgressProxy
			if k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, &ep) != nil {
				return false
			}
			cond := meta.FindStatusCondition(ep.Status.Conditions, "Degraded")
			return cond != nil && string(cond.Status) == wantStatus && (wantMessage == "" || cond.Message == wantMessage)
		}, 60*time.Second, 200*time.Millisecond, "%s should report Degraded=%s %s", name, wantStatus, wantMessage)
	}

	got := create("zero", 0, true)
	require.Len(t, got, 1)
	assert.Contains(t, got[0], "spec.targetCPUUtilizationPercentage: 0 is below 1")
	requireDegraded("zero", "True", `reconcile proxy HPA: HorizontalPodAutoscaler.autoscaling "zero-proxy" is invalid: `+
		`spec.metrics[0].resource.target.averageUtilization: Invalid value: 0: must be greater than 0`)

	assert.Empty(t, create("high", math.MaxInt32, true))
	requireDegraded("high", "False", "")
	var hpa autoscalingv2.HorizontalPodAutoscaler
	require.NoError(t, k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: proxyChildName("high")}, &hpa))
	require.Len(t, hpa.Spec.Metrics, 1)
	assert.Equal(t, int32(math.MaxInt32), *hpa.Spec.Metrics[0].Resource.Target.AverageUtilization)

	assert.Empty(t, create("own-autoscaler", 0, false))
	requireDegraded("own-autoscaler", "False", "")
}
