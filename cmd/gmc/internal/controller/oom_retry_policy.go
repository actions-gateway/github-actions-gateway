package controller

import (
	"context"
	"slices"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gmcv2 "github.com/actions-gateway/github-actions-gateway/api/v2"
)

// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingadmissionpolicies;validatingadmissionpolicybindings,verbs=get;list;watch

const (
	oomRetryPolicyAuto                 = "Auto"
	oomRetryPolicyAssumeContainerLimit = "AssumeContainerLimit"
	oomRetryPolicyUseReportedLimit     = "UseReportedLimit"

	// oomConditionGuardLabel marks the oom-reporter chart's binding that lets no one but its
	// controller write an oom.actions-gateway.com condition in the namespaces it selects.
	oomConditionGuardLabel = "oom.actions-gateway.com/condition-guard"
)

// resolveOOMRetryPolicy is the oomRetryPolicy in effect for ag: its spec's, or for Auto
// (and unset), UseReportedLimit where a reporter guard covers ag's namespace.
func resolveOOMRetryPolicy(ctx context.Context, c client.Reader, ag *gmcv2.ActionsGateway) (string, error) {
	switch ag.Spec.OOMRetryPolicy {
	case oomRetryPolicyAssumeContainerLimit, oomRetryPolicyUseReportedLimit:
		return ag.Spec.OOMRetryPolicy, nil
	}
	guarded, err := oomConditionsGuarded(ctx, c, ag.Namespace)
	if err != nil || !guarded {
		return oomRetryPolicyAssumeContainerLimit, err
	}
	return oomRetryPolicyUseReportedLimit, nil
}

// oomConditionsGuarded reports whether a denying guard binding, whose policy exists,
// selects namespace.
func oomConditionsGuarded(ctx context.Context, c client.Reader, namespace string) (bool, error) {
	var bindings admissionregistrationv1.ValidatingAdmissionPolicyBindingList
	if err := c.List(ctx, &bindings, client.MatchingLabels{oomConditionGuardLabel: "true"}); err != nil {
		return false, err
	}
	if len(bindings.Items) == 0 {
		return false, nil
	}
	var ns corev1.Namespace
	if err := c.Get(ctx, types.NamespacedName{Name: namespace}, &ns); err != nil {
		return false, err
	}
	for i := range bindings.Items {
		b := &bindings.Items[i]
		if !slices.Contains(b.Spec.ValidationActions, admissionregistrationv1.Deny) || !selectsNamespace(b, &ns) {
			continue
		}
		var policy admissionregistrationv1.ValidatingAdmissionPolicy
		err := c.Get(ctx, types.NamespacedName{Name: b.Spec.PolicyName}, &policy)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return false, err
		}
		return true, nil
	}
	return false, nil
}

// selectsNamespace reports whether b's namespaceSelector matches ns; a binding without one
// selects every namespace.
func selectsNamespace(b *admissionregistrationv1.ValidatingAdmissionPolicyBinding, ns *corev1.Namespace) bool {
	if b.Spec.MatchResources == nil || b.Spec.MatchResources.NamespaceSelector == nil {
		return true
	}
	sel, err := metav1.LabelSelectorAsSelector(b.Spec.MatchResources.NamespaceSelector)
	if err != nil {
		return false
	}
	return sel.Matches(labels.Set(ns.Labels))
}

// guardToActionsGateways re-resolves every gateway when a reporter guard binding changes.
func (r *ActionsGatewayV2Reconciler) guardToActionsGateways(ctx context.Context, obj client.Object) []ctrl.Request {
	if obj.GetLabels()[oomConditionGuardLabel] != "true" {
		return nil
	}
	var ags gmcv2.ActionsGatewayList
	if err := r.List(ctx, &ags); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "listing ActionsGateways for a reporter guard change")
		return nil
	}
	reqs := make([]ctrl.Request, 0, len(ags.Items))
	for i := range ags.Items {
		reqs = append(reqs, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&ags.Items[i])})
	}
	return reqs
}
