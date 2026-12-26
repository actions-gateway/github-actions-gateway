package controller

import (
	"context"
	"testing"

	gmcv2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

// TestPriorityClassAllowlistPredicate_MatchesOnlyDesignatedObject verifies the
// PriorityClass allowlist reconciler's namePredicate accepts only the designated
// object. The kind is cluster-scoped, so the name alone identifies the
// object and there is no namespace to disambiguate.
func TestPriorityClassAllowlistPredicate_MatchesOnlyDesignatedObject(t *testing.T) {
	r := &PriorityClassAllowlistReconciler{Name: "gag-priorityclass-allowlist"}
	p := r.namePredicate()

	designated := &gmcv2.PriorityClassAllowlist{ObjectMeta: metav1.ObjectMeta{Name: "gag-priorityclass-allowlist"}}
	assert.True(t, p.Update(event.UpdateEvent{ObjectOld: designated, ObjectNew: designated}), "the designated object must match")

	wrongName := &gmcv2.PriorityClassAllowlist{ObjectMeta: metav1.ObjectMeta{Name: "unrelated"}}
	assert.False(t, p.Update(event.UpdateEvent{ObjectOld: wrongName, ObjectNew: wrongName}), "a different-name object must not match")
}

// TestV2TenantNamespacePredicate_MatchesOnlyMarkedNamespaces verifies the
// predicate accepts a namespace carrying the exact tenant marker label/value and
// rejects both an unmarked namespace and one with a wrong-value marker label.
func TestV2TenantNamespacePredicate_MatchesOnlyMarkedNamespaces(t *testing.T) {
	p := v2TenantNamespacePredicate()

	marked := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:   "tenant-a",
		Labels: map[string]string{gmcv2.TenantNamespaceMarkerLabel: gmcv2.TenantNamespaceMarkerValue},
	}}
	assert.True(t, p.Create(event.CreateEvent{Object: marked}), "a namespace with the exact marker label/value must match")

	unmarked := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system"}}
	assert.False(t, p.Create(event.CreateEvent{Object: unmarked}), "a namespace with no marker label must not match")

	wrongValue := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:   "tenant-b",
		Labels: map[string]string{gmcv2.TenantNamespaceMarkerLabel: "false"},
	}}
	assert.False(t, p.Create(event.CreateEvent{Object: wrongValue}), "a namespace with a wrong marker value must not match")
}

func TestClusterRunnerTemplateReaderBindingToActionsGateway(t *testing.T) {
	ag := v2Gateway("gw", "tenant-a", "gh-creds", "")
	assert.Equal(t,
		[]ctrl.Request{{NamespacedName: types.NamespacedName{Namespace: "tenant-a", Name: "gw"}}},
		clusterRunnerTemplateReaderBindingToActionsGateway(context.Background(), buildClusterRunnerTemplateReaderBinding(ag)))

	for _, name := range []string{"cluster-admin", clusterRunnerTemplateReaderRole, clusterRunnerTemplateReaderRole + ".tenant-a"} {
		crb := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}}
		assert.Empty(t, clusterRunnerTemplateReaderBindingToActionsGateway(context.Background(), crb), name)
	}
}
