package controller

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// applyManagedChild is the CreateOrPatch code path the GMC's child-object apply*
// helpers share. A Secret goes through applyManagedSecret instead, and the AGC
// VerticalPodAutoscaler calls CreateOrPatch itself.
//
// It keys obj by desired's namespace and name, then creates or patches the live
// object: it merges the controller-managed labels over the live ones, invokes
// copyManaged to copy the type-specific managed fields (nil for a labels-only
// child), and stamps a controller owner reference when owner is non-nil. obj must
// be an empty shell of desired's concrete type; for an unstructured child the
// caller sets the GVK on the shell before calling.
//
// owner selects whether cascade garbage collection also reclaims the child (set)
// or only the reconciler's own delete does (nil). Every namespaced child the
// ActionsGateway and EgressProxy reconcilers apply here passes a non-nil owner:
// dropping it leaks the child when the finalizer is force-removed, and the
// apply_helpers ownerRef-contract tests pin each helper. The nil callers are the
// cluster-scoped applyClusterRunnerTemplateReaderBinding, which a namespaced
// ActionsGateway cannot own, and the TenantSecretAccessReconciler's reader
// RoleBinding, which no object owns.
func applyManagedChild[T client.Object](
	ctx context.Context,
	c client.Client,
	scheme *runtime.Scheme,
	owner client.Object,
	obj T,
	desired T,
	copyManaged func() error,
) error {
	obj.SetNamespace(desired.GetNamespace())
	obj.SetName(desired.GetName())
	_, err := controllerutil.CreateOrPatch(ctx, c, obj, func() error {
		mergeLabels(obj, desired.GetLabels())
		if copyManaged != nil {
			if err := copyManaged(); err != nil {
				return err
			}
		}
		if owner != nil {
			return setControllerOwner(owner, obj, scheme)
		}
		return nil
	})
	return err
}

// applyManagedSecret is applyManagedChild for a Secret the owner controls, writing
// its labels, type and data. It reads then updates rather than patching, because
// the GMC holds no patch on Secrets: a PATCH response carries the stored object, so
// the verb would read any Secret admission lets through, beyond the tenant
// namespaces its read binding covers. The update carries the read's
// resourceVersion, so a concurrent writer conflicts and the reconcile retries.
func applyManagedSecret(ctx context.Context, c client.Client, scheme *runtime.Scheme, owner client.Object, desired *corev1.Secret) error {
	obj := &corev1.Secret{}
	obj.SetNamespace(desired.Namespace)
	obj.SetName(desired.Name)
	_, err := controllerutil.CreateOrUpdate(ctx, c, obj, func() error {
		mergeLabels(obj, desired.Labels)
		obj.Type = desired.Type
		obj.Data = desired.Data
		return setControllerOwner(owner, obj, scheme)
	})
	return err
}

// setControllerOwner makes owner the controller of child without blockOwnerDeletion,
// which the OwnerReferencesPermissionEnforcement admission plugin refuses from a writer
// lacking update on the owner's finalizers. A child already carrying the field keeps
// it: that plugin also requires delete on a child whose owner references change, and
// the GMC holds none on Secrets.
func setControllerOwner(owner, child client.Object, scheme *runtime.Scheme) error {
	blocking := false
	if ref := metav1.GetControllerOf(child); ref != nil && ref.UID == owner.GetUID() && ref.BlockOwnerDeletion != nil {
		blocking = *ref.BlockOwnerDeletion
	}
	return controllerutil.SetControllerReference(owner, child, scheme, controllerutil.WithBlockOwnerDeletion(blocking))
}

// mergeLabels writes desired over obj's live labels, leaving every key the GMC does
// not set untouched, so a label another controller or an operator added survives
// the apply. A key the GMC stops setting is therefore never removed; no
// child has ever dropped one, and a removal would need a tracked owned-key set.
func mergeLabels(obj client.Object, desired map[string]string) {
	labels := obj.GetLabels()
	if labels == nil {
		labels = make(map[string]string, len(desired))
	}
	for k, v := range desired {
		labels[k] = v
	}
	obj.SetLabels(labels)
}
