package v2

import (
	"context"
	"fmt"
	"net"
	"os"
	"slices"

	agcv2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/actions-gateway/github-actions-gateway/gmc/internal/allowlist"
	"github.com/actions-gateway/github-actions-gateway/gmc/internal/controller"
	"github.com/actions-gateway/github-actions-gateway/gmc/internal/webhook/noproxy"
	"github.com/actions-gateway/github-actions-gateway/gmc/internal/webhook/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// validateFQDNBackend rejects an EgressProxy whose egressPolicyMode requests the FQDN
// intent on a cluster that declares no FQDN egress backend (--fqdn-policy-backend=none,
// the secure default). This is the fail-closed-and-loud contract of the intent/backend
// split: the operator learns at apply time, not from a stranded proxy pool that
// silently goes Degraded.
func validateFQDNBackend(mode agcv2.EgressPolicyMode, backend controller.FQDNBackend) error {
	// Only an explicitly-configured cilium/calico/gke backend admits FQDN intent; none,
	// the empty zero value, and any other value all fail closed (main.go normalizes the
	// flag via ParseFQDNBackend, so only valid values reach production).
	backendConfigured := backend == controller.FQDNBackendCilium ||
		backend == controller.FQDNBackendCalico ||
		backend == controller.FQDNBackendGKE
	if mode == agcv2.EgressPolicyModeFQDN && !backendConfigured {
		return fmt.Errorf(
			"spec.egressPolicyMode: FQDN requires the platform operator to configure an FQDN egress backend (GMC --fqdn-policy-backend=cilium|calico|gke); this cluster has none. Use egressPolicyMode: CIDR, or ask the platform operator to enable an FQDN backend")
	}
	return nil
}

// validateEgressDestinations rejects any EgressProxy.spec.destinationFQDNs /
// destinationCIDRs entry the platform allowlist does not cover. The
// EgressProxy is a namespace-scoped, tenant-authorable CR, so opening egress beyond
// the implicit GitHub set is an admin decision: a tenant may *request* a destination
// for GitOps ergonomics, but only the platform-owned --allowed-egress-fqdns /
// --allowed-egress-cidrs allowlist (plus its watched ConfigMap) decides what is
// permitted. Both empty ⇒ deny-all-non-GitHub (secure default).
//
// The complementary host-suffix-requires-FQDN-mode coupling is enforced by the CRD's
// CEL XValidation, so it is not re-checked here.
func validateEgressDestinations(spec *agcv2.EgressProxySpec, list *allowlist.EgressDestinationAllowlist) error {
	for _, fqdn := range spec.DestinationFQDNs {
		if !list.CoversFQDN(fqdn) {
			return fmt.Errorf(
				"spec.destinationFQDNs: %q is not permitted by the platform egress allowlist; allowed FQDN suffixes: %v (set by the GMC --allowed-egress-fqdns flag / its watched ConfigMap; empty forbids all non-GitHub destinations)",
				fqdn, list.FQDNSuffixes())
		}
	}
	for _, cidr := range spec.DestinationCIDRs {
		_, n, err := net.ParseCIDR(cidr)
		if err != nil {
			// The CRD CEL validates CIDR syntax; this is defense-in-depth.
			return fmt.Errorf("spec.destinationCIDRs: %q is not a valid CIDR: %w", cidr, err)
		}
		if !list.CoversCIDR(n) {
			return fmt.Errorf(
				"spec.destinationCIDRs: %q is not contained in the platform egress allowlist; allowed CIDRs: %v (set by the GMC --allowed-egress-cidrs flag / its watched ConfigMap; empty forbids all non-GitHub destinations)",
				cidr, list.CIDRStrings())
		}
	}
	return nil
}

// validateNoProxyCIDRs rejects any spec.noProxyCIDRs entry that would route GitHub
// traffic around the per-tenant egress proxy, defeating egress-IP attribution
// (mechanism and rationale live in the shared noproxy package). The EgressProxy
// carries no gitHubURL of its own — referring gateways bind the GitHub host — so
// beyond the static public GitHub host set, the guard resolves every referrer's
// gitHubURL host (including a GitHub Enterprise Server host, and referrers in a
// namespace the proxy grants) through the uncached API reader and protects those
// too (see noproxy_referrers.go). The referrer half fails closed on read
// errors. A nil reader skips only that half (direct-construction unit tests);
// production and envtest always wire one.
//
// old is nil on create. On update the guard judges only what the write changes: the
// entries against the public hosts and every referrer when noProxyCIDRs changed,
// and otherwise the unchanged entries against the referrers in a namespace the
// write newly grants. A proxy stored before a rule tightened therefore still takes
// an edit to any other field.
func (v *EgressProxyCustomValidator) validateNoProxyCIDRs(ctx context.Context, old, ep *agcv2.EgressProxy) error {
	entries := ep.Spec.NoProxyCIDRs
	entriesChanged := old == nil || !slices.Equal(old.Spec.NoProxyCIDRs, entries)
	if entriesChanged {
		if err := noproxy.ValidateEntries("spec.noProxyCIDRs", entries, noproxy.GitHubHosts); err != nil {
			return err
		}
	}
	if len(entries) == 0 || v.reader == nil {
		return nil
	}
	// storedPair reports a referrer whose pairing with these entries predates the write.
	storedPair := func(referrerNS string) bool {
		return !entriesChanged && (referrerNS == ep.Namespace || controller.ProxyShareGranted(old, referrerNS))
	}
	if !entriesChanged && (ep.Spec.Sharing == nil || !slices.ContainsFunc(ep.Spec.Sharing.AllowedNamespaces,
		func(ns string) bool { return !storedPair(ns) })) {
		return nil
	}
	hosts, err := referrerGitHubHosts(ctx, v.reader, ep)
	if err != nil {
		// Fail closed: admitting an unverifiable entry is the bypass this guard
		// exists to prevent.
		return fmt.Errorf("cannot verify spec.noProxyCIDRs against referring gateways' GitHub hosts: %w", err)
	}
	for _, rh := range hosts {
		if storedPair(rh.namespace) {
			continue
		}
		if err := noproxy.ValidateEntries("spec.noProxyCIDRs", entries, []string{rh.host}); err != nil {
			return fmt.Errorf("%w (GitHub host bound by referring %s)", err, rh.boundBy)
		}
	}
	return nil
}

// targetCPUWarnings warns, and never refuses, when the managed HPA would carry a
// targetCPUUtilizationPercentage the API server rejects. There is no upper bound to
// check: an HPA accepts a target above 100. With managedAutoscaling false the field is
// unused, so any value passes silently.
//
// TODO(Q1526): reject the value instead of warning.
func targetCPUWarnings(spec *agcv2.EgressProxySpec) admission.Warnings {
	target, managed := spec.TargetCPUUtilizationPercentage, spec.ManagedAutoscaling
	if target == nil || *target >= 1 || (managed != nil && !*managed) {
		return nil
	}
	return admission.Warnings{fmt.Sprintf(
		"spec.targetCPUUtilizationPercentage: %d is below 1, the lowest target a HorizontalPodAutoscaler accepts, "+
			"so the GMC cannot apply this pool's autoscaler and the EgressProxy goes Degraded. "+
			"A later release, no earlier than v2.4.0, will reject this value. "+
			"Set it to 1 or higher, or set spec.managedAutoscaling: false to bring your own autoscaler",
		*target)}
}

// +kubebuilder:webhook:path=/validate-actions-gateway-com-v2-egressproxy,mutating=false,failurePolicy=fail,sideEffects=None,groups=actions-gateway.com,resources=egressproxies,verbs=create;update,versions=v2,name=vegressproxy-v2.kb.io,admissionReviewVersions=v1

// EgressProxyCustomValidator validates the namespaced, tenant-authorable EgressProxy
// data kind, gating its destinationFQDNs/destinationCIDRs against the platform-owned
// egress allowlist, its noProxyCIDRs against the GitHub proxy-bypass
// footgun, and its spec.scheduling.priorityClassName against the infra-only
// PriorityClass allowlist.
//
// +kubebuilder:object:generate=false
type EgressProxyCustomValidator struct {
	// Allowlist is the shared platform egress allowlist (static flags ∪ ConfigMap
	// dynamic set). A nil allowlist denies every non-GitHub destination.
	Allowlist *allowlist.EgressDestinationAllowlist
	// FQDNBackend is the cluster's operator-selected FQDN egress backend (the GMC
	// --fqdn-policy-backend flag). The secure default (none) rejects FQDN intent at
	// admission.
	FQDNBackend controller.FQDNBackend
	// InfraPriorityClasses is the infra-only PriorityClass allowlist
	// (--allowed-infra-priority-classes), disjoint from the worker allowlist. A
	// nil allowlist forbids every named class (the secure default), so only an
	// empty/unset spec.scheduling.priorityClassName passes.
	InfraPriorityClasses *allowlist.PriorityClassAllowlist

	// reader resolves the proxy's referrers (ActionsGateways/RunnerSets) so their
	// gitHubURL hosts — a GitHub Enterprise Server host in particular — join the
	// noProxyCIDRs protected set. It is the manager's uncached API reader in
	// production (wired by SetupEgressProxyWebhookWithManager): admitting a bypass
	// through a stale cache is the failure mode the guard prevents, mirroring the
	// RunnerSet uniqueness guard. A nil reader skips only the referrer half of the
	// check (direct-construction unit tests); the public GitHub host set is always
	// enforced.
	reader client.Reader

	// reservedNamespaces is the set of namespaces where an EgressProxy may not be
	// created: the CR makes the GMC provision a proxy Deployment/HPA/PDB and
	// NetworkPolicies into its namespace, which must never land in
	// kube-system/kube-public or the GMC's own install namespace. Built by
	// SetupEgressProxyWebhookWithManager from validation.ReservedNamespaces; a nil
	// set disables the guard (direct-construction unit tests not exercising it).
	reservedNamespaces map[string]bool
}

// validate runs the shared admission checks for both create and update: it rejects an
// FQDN intent with no operator backend, gates any extra destinations against the
// platform allowlist, and rejects noProxyCIDRs entries that would bypass the proxy for
// GitHub. old is the stored object on update and nil on create. An admitted write can
// still carry a warning (targetCPUWarnings).
func (v *EgressProxyCustomValidator) validate(ctx context.Context, verb string, old, obj *agcv2.EgressProxy) (admission.Warnings, error) {
	if err := validateFQDNBackend(obj.Spec.EgressPolicyMode, v.FQDNBackend); err != nil {
		return nil, logRejection(ctx, "EgressProxy", verb, obj.Namespace, obj.Name, err)
	}
	if err := validateEgressDestinations(&obj.Spec, v.Allowlist); err != nil {
		return nil, logRejection(ctx, "EgressProxy", verb, obj.Namespace, obj.Name, err)
	}
	if err := v.validateNoProxyCIDRs(ctx, old, obj); err != nil {
		return nil, logRejection(ctx, "EgressProxy", verb, obj.Namespace, obj.Name, err)
	}
	if err := validateSchedulingPriorityClass(obj.Spec.Scheduling, v.InfraPriorityClasses); err != nil {
		return nil, logRejection(ctx, "EgressProxy", verb, obj.Namespace, obj.Name, err)
	}
	return targetCPUWarnings(&obj.Spec), nil
}

// ValidateCreate rejects an EgressProxy created in a reserved namespace,
// requesting an off-allowlist destination, or carrying an FQDN intent with no operator
// backend. The reserved-namespace guard is create-only, matching the v1 gateway webhook
// (namespace is immutable).
func (v *EgressProxyCustomValidator) ValidateCreate(ctx context.Context, obj *agcv2.EgressProxy) (admission.Warnings, error) {
	if v.reservedNamespaces[obj.Namespace] {
		return nil, logRejection(ctx, "EgressProxy", "create", obj.Namespace, obj.Name,
			fmt.Errorf("EgressProxy may not be created in reserved namespace %q", obj.Namespace))
	}
	return v.validate(ctx, "create", nil, obj)
}

// ValidateUpdate applies the same gates on update, so widening the destinations or
// switching mode on an existing EgressProxy is checked too. Deletion-only updates —
// deletionTimestamp set, spec unchanged — are admitted without re-validation (see
// validation.DeletionOnlyUpdate).
func (v *EgressProxyCustomValidator) ValidateUpdate(ctx context.Context, oldObj, newObj *agcv2.EgressProxy) (admission.Warnings, error) {
	if validation.DeletionOnlyUpdate(newObj, oldObj.Spec, newObj.Spec) {
		return nil, nil
	}
	return v.validate(ctx, "update", oldObj, newObj)
}

// ValidateDelete is a no-op.
func (v *EgressProxyCustomValidator) ValidateDelete(_ context.Context, _ *agcv2.EgressProxy) (admission.Warnings, error) {
	return nil, nil
}

// SetupEgressProxyWebhookWithManager registers the validating webhook for the
// EgressProxy data kind, wired to the shared platform egress allowlist, the cluster's
// FQDN egress backend, the infra-only PriorityClass allowlist, the manager's
// uncached API reader for the referrer-aware noProxyCIDRs guard, and the
// reserved-namespace set.
// The manager's scheme must already include agcv2 (the GMC registers it at
// startup).
func SetupEgressProxyWebhookWithManager(mgr ctrl.Manager, list *allowlist.EgressDestinationAllowlist, backend controller.FQDNBackend, infraPriorityClasses *allowlist.PriorityClassAllowlist) error {
	v := &EgressProxyCustomValidator{
		Allowlist:            list,
		FQDNBackend:          backend,
		InfraPriorityClasses: infraPriorityClasses,
		reader:               mgr.GetAPIReader(),
		// The GMC's own install namespace comes from the POD_NAMESPACE env
		// var (populated by the Deployment via the downward API), as in the
		// ActionsGateway webhook.
		reservedNamespaces: validation.ReservedNamespaces(os.Getenv("POD_NAMESPACE")),
	}
	if err := ctrl.NewWebhookManagedBy(mgr, &agcv2.EgressProxy{}).
		WithValidator(v).
		Complete(); err != nil {
		return fmt.Errorf("register EgressProxy webhook: %w", err)
	}
	return nil
}
