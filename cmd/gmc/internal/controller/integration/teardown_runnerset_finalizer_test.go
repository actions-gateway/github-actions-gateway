//go:build integration

package integration_test

import (
	"testing"
	"time"

	gmcv2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/onsi/gomega"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// TestGMC_Teardown_WaitsForTheAGCToReleaseItsSets: a gateway deleted while a set still
// carries the AGC's finalizer keeps the AGC until the finalizer is gone, then finishes,
// and the set is kept.
func TestGMC_Teardown_WaitsForTheAGCToReleaseItsSets(t *testing.T) {
	const ns, gwName, setName = "teardown-release-tenant", "gw-release", "release-set"
	ag, _ := teardownTenant(t, ns, gwName, setName)
	g := gomega.NewWithT(t)
	key := types.NamespacedName{Namespace: ns, Name: setName}
	setFinalizers := func(patch string) {
		t.Helper()
		var rs gmcv2.RunnerSet
		require.NoError(t, k8sClient.Get(ctx, key, &rs))
		require.NoError(t, k8sClient.Patch(ctx, &rs, client.RawPatch(types.MergePatchType, []byte(patch))))
	}
	setFinalizers(`{"metadata":{"finalizers":["` + gmcv2.RunnerSetFinalizer + `"]}}`)
	t.Cleanup(func() {
		var rs gmcv2.RunnerSet
		if k8sClient.Get(ctx, key, &rs) == nil {
			_ = k8sClient.Patch(ctx, &rs, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`)))
		}
	})

	require.NoError(t, k8sClient.Delete(ctx, ag))
	g.Eventually(func() string { return gatewayEventNote(ns, gwName, "WaitingForWorkerDrain") },
		20*time.Second, 100*time.Millisecond).Should(gomega.And(
		gomega.ContainSubstring(gmcv2.RunnerSetFinalizer), gomega.ContainSubstring(setName)),
		"teardown must name the set it is waiting on")
	g.Consistently(func() bool { return agcGone(ns, gwName) }, 3*time.Second, 100*time.Millisecond).Should(gomega.BeFalse(),
		"only the AGC removes the finalizer, so it must outlive the wait")

	// The AGC's part.
	setFinalizers(`{"metadata":{"finalizers":null}}`)
	g.Eventually(func() bool { return gatewayGone(ag) }, 20*time.Second, 100*time.Millisecond).Should(gomega.BeTrue())
	require.NoError(t, k8sClient.Get(ctx, key, &gmcv2.RunnerSet{}), "deleting a gateway keeps its sets")
}
