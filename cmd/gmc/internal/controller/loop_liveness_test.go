package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	gmcv2 "github.com/actions-gateway/github-actions-gateway/api/v2"
)

func TestActionsGatewayV2Reconcile_LoopLivenessCheck(t *testing.T) {
	scheme := actionsGatewayV2TestScheme(t)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team-a"}}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "github-app", Namespace: "team-a"}}
	proxy := &gmcv2.EgressProxy{ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: "team-a"}}
	ag := v2Gateway("gw", "team-a", "github-app", "shared")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ns, secret, proxy, ag).WithStatusSubresource(ag).Build()

	// One gateway through both flips, so turning the check back on has to remove the
	// variable from the Deployment that carries it.
	for _, step := range []struct {
		name     string
		disabled bool
		want     []string
	}{
		{name: "on by default, with the pod template unchanged"},
		{name: "off", disabled: true, want: []string{"false"}},
		{name: "back on"},
	} {
		r := &ActionsGatewayV2Reconciler{Client: c, Scheme: scheme, AGCImage: "agc:test", DisableLoopLivenessCheck: step.disabled}
		reconcileV2Gateway(t, r, "team-a", "gw")

		var dep appsv1.Deployment
		require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "team-a", Name: agcNameV2(ag)}, &dep))
		require.Len(t, dep.Spec.Template.Spec.Containers, 1)
		var got []string
		for _, e := range dep.Spec.Template.Spec.Containers[0].Env {
			if e.Name == "AGC_LOOP_LIVENESS_CHECK" {
				got = append(got, e.Value)
			}
		}
		assert.Equal(t, step.want, got, step.name)
	}
}
