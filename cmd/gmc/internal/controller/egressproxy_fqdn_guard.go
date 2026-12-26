package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	gmcv2 "github.com/actions-gateway/github-actions-gateway/api/v2"
)

// fqdnUnenforceableError reports that the cluster's CNI policy API cannot hold the
// hostname rule, so retrying cannot help until the backend or the mode changes.
type fqdnUnenforceableError struct {
	kind string
	err  error
}

func (e *fqdnUnenforceableError) Error() string {
	msg := fmt.Sprintf("this cluster's %s cannot filter egress by hostname, so the pool has no FQDN policy and its GitHub egress is denied", e.kind)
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
		open, err := r.storedCalicoPolicyIsOpen(ctx, desired)
		if err != nil {
			return errors.Join(applyErr, fmt.Errorf("could not check whether a stored %s admits every address on TCP 443: %w", kind, err))
		}
		if open {
			if err := r.deleteCNIPolicy(ctx, desired.GetNamespace(), desired.GetName(), calicoNetworkPolicyGVK); err != nil {
				return errors.Join(applyErr, fmt.Errorf("remove the stored %s, which admits every address on TCP 443: %w", kind, err))
			}
			logf.FromContext(ctx).Info("removed a stored Calico NetworkPolicy that admitted every address on TCP 443", "policy", desired.GetName())
			r.recordEvent(ep, corev1.EventTypeWarning, gmcv2.ReasonFQDNPolicyUnenforceable, "RemovePolicy",
				"removed Calico NetworkPolicy %s, which admitted every address on TCP 443", desired.GetName())
			return &fqdnUnenforceableError{kind: kind, err: applyErr}
		}
	}
	if isUnknownFieldError(applyErr) {
		return &fqdnUnenforceableError{kind: kind, err: applyErr}
	}
	return applyErr
}

// storedCalicoPolicyIsOpen reports whether the policy the server now holds under
// desired's name has an egress Allow rule that restricts no destination. A missing
// policy, or a cluster with no such kind, is not open.
func (r *EgressProxyReconciler) storedCalicoPolicyIsOpen(ctx context.Context, desired *unstructured.Unstructured) (bool, error) {
	stored := &unstructured.Unstructured{}
	stored.SetGroupVersionKind(calicoNetworkPolicyGVK)
	if err := r.Get(ctx, client.ObjectKeyFromObject(desired), stored); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return false, nil
		}
		return false, err
	}
	return calicoEgressIsOpen(stored), nil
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
