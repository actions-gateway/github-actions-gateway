package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	gmcv2 "github.com/actions-gateway/github-actions-gateway/api/v2"
)

// fqdnUnenforceableError reports that the cluster's CNI policy API cannot hold the
// hostname rule, so retrying cannot help until the backend or the mode changes.
type fqdnUnenforceableError struct {
	kind string
	// kept is whether the server still holds a policy it accepted earlier.
	kept bool
	err  error
}

func (e *fqdnUnenforceableError) Error() string {
	msg := fmt.Sprintf("this cluster's %s cannot filter egress by hostname, so the pool has no FQDN policy and its GitHub egress is denied", e.kind)
	if e.kept {
		msg = fmt.Sprintf("this cluster's %s refused a field of the hostname policy, so the policy it stored earlier stays in force and may be out of date", e.kind)
	}
	if e.kind == calicoKindName {
		msg += "; open-source Calico has no DNS policy: use egressPolicyMode CIDR"
	}
	if e.err != nil {
		cause := e.err.Error()
		// The error for a refused patch opens with the whole patch, which can exceed the
		// 1024 characters an Event may hold.
		if i := strings.Index(cause, unknownFieldText); i >= 0 {
			cause = cause[i:]
		}
		msg += ": " + cause
	}
	return msg
}

func (e *fqdnUnenforceableError) Unwrap() error { return e.err }

// calicoKindName is how messages name Calico's NetworkPolicy, whose bare kind is also
// the standard one's.
const calicoKindName = "Calico NetworkPolicy (projectcalico.org/v3)"

// applyFQDNPolicy writes a CNI-native FQDN policy and never leaves behind one the
// server stored without its hostnames.
//
// The write is strict, because a server otherwise drops a field it does not know and
// stores the rest: for Calico that is an Allow on TCP 443 with no destination, open to
// every address. Calico's policy is then checked whatever the write returned. A refused
// write leaves an older open policy in place, and an aggregated API server may ignore
// strict validation.
func (r *EgressProxyReconciler) applyFQDNPolicy(ctx context.Context, ep *gmcv2.EgressProxy, desired *unstructured.Unstructured) error {
	kind := desired.GetKind()
	isCalico := desired.GroupVersionKind() == calicoNetworkPolicyGVK
	if isCalico {
		kind = calicoKindName
	}
	applyErr := r.applyCNIPolicy(ctx, ep, desired)

	if isCalico {
		stored, err := r.storedFQDNPolicy(ctx, ep, calicoNetworkPolicyGVK)
		if err != nil {
			return errors.Join(applyErr, fmt.Errorf("could not check whether a stored %s admits every address on TCP 443: %w", kind, err))
		}
		if stored != nil && calicoEgressIsOpen(stored) {
			if err := r.deleteOpenCalicoPolicy(ctx, ep); err != nil {
				return errors.Join(applyErr, err)
			}
			return &fqdnUnenforceableError{kind: kind, err: applyErr}
		}
	}
	if isUnknownFieldError(applyErr) {
		stored, err := r.storedFQDNPolicy(ctx, ep, desired.GroupVersionKind())
		if err != nil {
			return errors.Join(applyErr, fmt.Errorf("read the stored %s: %w", kind, err))
		}
		return &fqdnUnenforceableError{kind: kind, kept: stored != nil, err: applyErr}
	}
	return applyErr
}

// removeOpenCalicoPolicy deletes the pool's stored Calico policy if it admits every
// address, for a reconcile that fails before reconcileFQDNPolicy. It keeps the policy
// while the base NetworkPolicy is missing: pods that no policy selects can reach
// everything, not only TCP 443.
func (r *EgressProxyReconciler) removeOpenCalicoPolicy(ctx context.Context, ep *gmcv2.EgressProxy) error {
	stored, err := r.storedFQDNPolicy(ctx, ep, calicoNetworkPolicyGVK)
	if err != nil {
		return fmt.Errorf("could not check whether a stored %s admits every address on TCP 443: %w", calicoKindName, err)
	}
	if stored == nil || !calicoEgressIsOpen(stored) {
		return nil
	}
	if err := r.Get(ctx, client.ObjectKey{Namespace: ep.Namespace, Name: proxyResourceName(ep)}, &networkingv1.NetworkPolicy{}); err != nil {
		return fmt.Errorf("left the stored %s, which admits every address on TCP 443, because the base NetworkPolicy could not be read: %w", calicoKindName, err)
	}
	return r.deleteOpenCalicoPolicy(ctx, ep)
}

// deleteOpenCalicoPolicy deletes a Calico policy found to admit every address, and
// records that in an Event.
func (r *EgressProxyReconciler) deleteOpenCalicoPolicy(ctx context.Context, ep *gmcv2.EgressProxy) error {
	name := egressProxyFQDNPolicyName(ep)
	if err := r.deleteCNIPolicy(ctx, ep.Namespace, name, calicoNetworkPolicyGVK); err != nil {
		return fmt.Errorf("remove the stored %s, which admits every address on TCP 443: %w", calicoKindName, err)
	}
	logf.FromContext(ctx).Info("removed a stored Calico NetworkPolicy that admitted every address on TCP 443", "policy", name)
	r.recordEvent(ep, corev1.EventTypeWarning, gmcv2.ReasonFQDNPolicyUnenforceable, "RemovePolicy",
		"removed Calico NetworkPolicy %s, which admitted every address on TCP 443", name)
	return nil
}

// calicoRefusesUnread reports whether the cluster refuses access to a Calico policy
// before looking it up, so that a refusal does not mean one is stored. It asks for a
// policy that does not exist: Calico's tier check comes before the lookup through
// 3.31 and after it from 3.32 (measured at v3.30.0 and v3.32.0).
func (r *EgressProxyReconciler) calicoRefusesUnread(ctx context.Context, ep *gmcv2.EgressProxy) bool {
	absent := &unstructured.Unstructured{}
	absent.SetGroupVersionKind(calicoNetworkPolicyGVK)
	// A suffix, because those versions take the tier from the name's first segment.
	key := client.ObjectKey{Namespace: ep.Namespace, Name: egressProxyFQDNPolicyName(ep) + "-absent"}
	return apierrors.IsForbidden(r.Get(ctx, key, absent))
}

// calicoUncheckedMessage names the policy that calicoRefusesUnread left unconfirmed.
func calicoUncheckedMessage(ep *gmcv2.EgressProxy) string {
	return fmt.Sprintf("this cluster refuses the GMC access to %s, so a %s left by an earlier fqdnPolicyBackend of calico would not be found or removed",
		calicoKindName, egressProxyFQDNPolicyName(ep))
}

// storedFQDNPolicy returns the pool's FQDN policy of the given kind as the server holds
// it, or nil if there is none or the cluster has no such kind.
func (r *EgressProxyReconciler) storedFQDNPolicy(ctx context.Context, ep *gmcv2.EgressProxy, gvk schema.GroupVersionKind) (*unstructured.Unstructured, error) {
	stored := &unstructured.Unstructured{}
	stored.SetGroupVersionKind(gvk)
	if err := r.Get(ctx, client.ObjectKey{Namespace: ep.Namespace, Name: egressProxyFQDNPolicyName(ep)}, stored); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, err
	}
	return stored, nil
}

// calicoDestinationFields are the Calico rule fields that limit an Allow to some
// destinations. The negated ones (notNets, notSelector) are absent: they admit
// everything else.
var calicoDestinationFields = []string{"domains", "nets", "selector", "namespaceSelector", "serviceAccounts", "services"}

// calicoEgressIsOpen reports whether policy has an egress Allow rule naming no
// destination. The GMC writes none, so one means the server dropped its hostnames.
func calicoEgressIsOpen(policy *unstructured.Unstructured) bool {
	rules, _, _ := unstructured.NestedSlice(policy.Object, "spec", "egress")
	for _, r := range rules {
		rule, ok := r.(map[string]interface{})
		if !ok || rule["action"] != "Allow" {
			continue
		}
		destination, _, _ := unstructured.NestedMap(rule, "destination")
		limited := false
		for _, field := range calicoDestinationFields {
			switch v := destination[field].(type) {
			case string:
				limited = limited || v != ""
			case []interface{}:
				limited = limited || len(v) > 0
			case map[string]interface{}:
				limited = limited || len(v) > 0
			}
		}
		if !limited {
			return true
		}
	}
	return false
}

// unknownFieldText opens the part of a strict-validation error that names the field.
const unknownFieldText = "unknown field"

// isUnknownFieldError reports whether err is a server refusing a field under strict
// validation. The API has no typed reason for it. Only the reported reason depends on
// this match, never whether an open policy is removed.
func isUnknownFieldError(err error) bool {
	return (apierrors.IsBadRequest(err) || apierrors.IsInvalid(err)) && strings.Contains(err.Error(), unknownFieldText)
}

// strictFieldValidation makes the server refuse a field it does not know.
const strictFieldValidation = client.FieldValidation(metav1.FieldValidationStrict)
