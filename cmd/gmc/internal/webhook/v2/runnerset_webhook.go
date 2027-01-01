package v2

import (
	"context"
	"fmt"

	agcv2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/actions-gateway/github-actions-gateway/gmc/internal/allowlist"
	"github.com/actions-gateway/github-actions-gateway/gmc/internal/scalesetscope"
	"github.com/actions-gateway/github-actions-gateway/gmc/internal/webhook/validation"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// +kubebuilder:webhook:path=/validate-actions-gateway-com-v2-runnerset,mutating=false,failurePolicy=fail,sideEffects=None,groups=actions-gateway.com,resources=runnersets,verbs=create;update,versions=v2,name=vrunnerset-v2.kb.io,admissionReviewVersions=v1

// The validator lists RunnerSets cluster-wide to enforce ScaleSet label uniqueness
// within a GitHub scope, so the GMC ServiceAccount needs read access to them
// (the AGC — not the GMC — owns their lifecycle, hence read-only here). The GMC's
// role is already a ClusterRole, so the existing rule covers the wider read. Since a
// ScaleSet set fails closed if this List is denied, the permission is mandatory once
// ScaleSet is the default: without it every ScaleSet RunnerSet is rejected
// `cannot list resource "runnersets"`.
// +kubebuilder:rbac:groups=actions-gateway.com,resources=runnersets,verbs=get;list;watch

// RunnerSetCustomValidator enforces the RunnerSet invariants a spec-scoped CRD CEL
// rule cannot express:
//
//   - No two RunnerSets in one GitHub scope may claim the same first runnerLabel.
//     The scale set's name IS that label, so two such sets would
//     register the same scale-set name at GitHub and collide.
//   - Every priorityTiers[].priorityClassName must be on the platform PriorityClass
//     allowlist: the allowlist is dynamic platform config CEL cannot read.
//
// +kubebuilder:object:generate=false
type RunnerSetCustomValidator struct {
	// PriorityClasses is the platform allowlist of cluster-scoped PriorityClass names
	// a tenant may reference in priorityTiers. A nil allowlist forbids every named
	// class (the secure default), matching the v1 ActionsGateway validator.
	PriorityClasses *allowlist.PriorityClassAllowlist

	// reader lists RunnerSets and the ActionsGateways that give them a GitHub scope
	// for the label-uniqueness guard, and resolves the gatewayRef/proxyRef pair
	// for the noProxyCIDRs GitHub-bypass guard (validateProxyGitHubBypass). It is
	// the manager's uncached API reader in production: a just-created sibling may
	// not be in the informer cache yet. A nil reader disables both checks
	// (direct-construction unit tests), and the GitHub host warning with them.
	reader client.Reader

	// egressAllowlist is the platform egress allowlist (--allowed-egress-fqdns) the
	// GitHub host warning judges the gateway's host against. A nil allowlist covers
	// nothing, as in the EgressProxy reconciler.
	egressAllowlist *allowlist.EgressDestinationAllowlist
}

// ValidateCreate rejects a RunnerSet naming an off-allowlist PriorityClass in
// priorityTiers, a ScaleSet RunnerSet whose single runnerLabel collides with an
// existing ScaleSet sibling under the same gateway, or a proxyRef naming an EgressProxy
// whose noProxyCIDRs would route the gateway's GitHub host around it. It warns, and
// never rejects, when the set's EgressProxy leaves that host out (gitHubHostWarnings).
func (v *RunnerSetCustomValidator) ValidateCreate(ctx context.Context, obj *agcv2.RunnerSet) (admission.Warnings, error) {
	if err := v.validatePriorityTiers(obj); err != nil {
		return nil, logRejection(ctx, "RunnerSet", "create", obj.Namespace, obj.Name, err)
	}
	if err := v.validateScaleSetLabelUniqueness(ctx, obj, false); err != nil {
		return nil, logRejection(ctx, "RunnerSet", "create", obj.Namespace, obj.Name, err)
	}
	if err := v.validateProxyGitHubBypass(ctx, nil, obj); err != nil {
		return nil, logRejection(ctx, "RunnerSet", "create", obj.Namespace, obj.Name, err)
	}
	return v.gitHubHostWarnings(ctx, obj), nil
}

// ValidateUpdate applies the same checks on update: an existing RunnerSet cannot be
// edited to smuggle in an off-allowlist PriorityClass, and runnerLabels, gatewayRef,
// and proxyRef can still change, so an update can still move a set onto a colliding
// label or bind the gateway's GitHub host to a proxy that excludes it. Deletion-only
// updates — deletionTimestamp set, spec unchanged — are admitted without
// re-validation (see validation.DeletionOnlyUpdate). The GitHub host warning
// repeats on every other update, an unchanged binding included.
func (v *RunnerSetCustomValidator) ValidateUpdate(ctx context.Context, oldObj, newObj *agcv2.RunnerSet) (admission.Warnings, error) {
	// The drain timeout of a deleting set and its action name nothing this webhook judges, and
	// changing them is how an operator ends the drain its delete waits for.
	oldSpec := oldObj.Spec
	oldSpec.ScaleSetDrainTimeout = newObj.Spec.ScaleSetDrainTimeout
	oldSpec.ScaleSetDrainTimeoutAction = newObj.Spec.ScaleSetDrainTimeoutAction
	if validation.DeletionOnlyUpdate(newObj, oldSpec, newObj.Spec) {
		return nil, nil
	}
	if err := v.validatePriorityTiers(newObj); err != nil {
		return nil, logRejection(ctx, "RunnerSet", "update", newObj.Namespace, newObj.Name, err)
	}
	if err := v.validateScaleSetLabelUniqueness(ctx, newObj, scaleSetClaimUnchanged(oldObj, newObj)); err != nil {
		return nil, logRejection(ctx, "RunnerSet", "update", newObj.Namespace, newObj.Name, err)
	}
	if err := v.validateProxyGitHubBypass(ctx, oldObj, newObj); err != nil {
		return nil, logRejection(ctx, "RunnerSet", "update", newObj.Namespace, newObj.Name, err)
	}
	return v.gitHubHostWarnings(ctx, newObj), nil
}

// validatePriorityTiers rejects any priorityTiers[].priorityClassName not on the
// platform PriorityClass allowlist. The AGC stamps the matched tier's class
// verbatim onto worker pods (provisioner.buildPod), so an ungated tier lets a
// tenant preempt other tenants' pods (docs/design/05-security.md § Cross-tenant
// pod preemption via PriorityClass). The tier name is required, so an empty
// string is itself off-allowlist rather than "unset".
func (v *RunnerSetCustomValidator) validatePriorityTiers(rs *agcv2.RunnerSet) error {
	for i, tier := range rs.Spec.PriorityTiers {
		if !v.PriorityClasses.Allowed(tier.PriorityClassName) {
			return fmt.Errorf(
				"priorityTiers[%d]: priorityClassName %q is not in the platform allowlist %v; "+
					"a PriorityClass sets the scheduler's preemption order across the whole cluster, so the platform admin must "+
					"pre-create it and add it to the GMC --allowed-priority-classes flag or the PriorityClassAllowlist the GMC watches",
				i, tier.PriorityClassName, v.PriorityClasses.Names())
		}
	}
	return nil
}

// ValidateDelete is a no-op.
func (v *RunnerSetCustomValidator) ValidateDelete(_ context.Context, _ *agcv2.RunnerSet) (admission.Warnings, error) {
	return nil, nil
}

// validateScaleSetLabelUniqueness rejects a RunnerSet whose FIRST runnerLabel is
// already claimed by another RunnerSet in the same GitHub scope: the org, enterprise,
// or repo its gateway's githubURL names. The first label is the scale set's name at
// GitHub, so the scope, NOT the namespace, is the uniqueness boundary (package
// scalesetscope). A same-gateway claim counts even when that gateway is not yet
// applied.
//
// A name another gateway's set has given up is refused too, while that set's status
// still holds it (scalesetscope.Inventory.HeldAgainst).
//
// Labels after the first are NOT checked: they are ordinary match targets, and
// which set an ambiguous runs-on reaches is GitHub's decision.
//
// The check is fail-closed: if a List errors, the request is rejected.
//
// claimUnchanged is true for an update that keeps the first label and the gateway.
// Such a write cannot create a collision, so it is judged on the scopes as written and
// a set stored under a public GitHub alias stays editable
// (scalesetscope.Claim.CollidesAsWritten).
func (v *RunnerSetCustomValidator) validateScaleSetLabelUniqueness(ctx context.Context, rs *agcv2.RunnerSet, claimUnchanged bool) error {
	if len(rs.Spec.RunnerLabels) == 0 {
		// MinItems=1 rejects this before the webhook runs; nothing to compare.
		return nil
	}
	if v.reader == nil {
		// No reader wired (direct-construction unit-test path); the integration/e2e
		// and production paths always wire the uncached API reader.
		return nil
	}
	inv, err := scalesetscope.Of(ctx, v.reader, nil)
	if err != nil {
		return fmt.Errorf(
			"cannot verify ScaleSet runnerLabel uniqueness for %q in namespace %q: %w",
			rs.Name, rs.Namespace, err)
	}
	self := scalesetscope.Claim{
		Namespace:      rs.Namespace,
		Name:           rs.Name,
		GatewayRef:     rs.Spec.GatewayRef.Name,
		Label:          rs.Spec.RunnerLabels[0],
		Scope:          inv.ScopeOf(rs.Namespace, rs.Spec.GatewayRef.Name),
		ScopeAsWritten: inv.ScopeAsWrittenOf(rs.Namespace, rs.Spec.GatewayRef.Name),
	}
	collides := scalesetscope.Claim.CollidesWith
	if claimUnchanged {
		collides = scalesetscope.Claim.CollidesAsWritten
	}
	for _, other := range inv.Claims {
		// On CREATE the new object is not yet persisted; on UPDATE it appears in the
		// inventory. Either way, skip the object being admitted.
		if other.Namespace == self.Namespace && other.Name == self.Name {
			continue
		}
		if collides(self, other) {
			return scaleSetConflictError(self, other)
		}
	}
	// Only a write that newly takes the name: an entry must not freeze a stored set.
	if !claimUnchanged {
		if held, ok := inv.HeldAgainst(self); ok {
			return scaleSetHeldError(self, held)
		}
	}
	return nil
}

// scaleSetClaimUnchanged reports whether an update keeps the set's claim on a
// scale-set name: the same first runnerLabel under the same gateway.
func scaleSetClaimUnchanged(oldObj, newObj *agcv2.RunnerSet) bool {
	return len(oldObj.Spec.RunnerLabels) > 0 && len(newObj.Spec.RunnerLabels) > 0 &&
		oldObj.Spec.RunnerLabels[0] == newObj.Spec.RunnerLabels[0] &&
		oldObj.Spec.GatewayRef.Name == newObj.Spec.GatewayRef.Name
}

// validateProxyGitHubBypass rejects a RunnerSet whose proxyRef names an EgressProxy
// whose noProxyCIDRs would route the set's GitHub host — its gateway's gitHubURL
// host, a GitHub Enterprise Server host in particular — around that proxy
// (noproxy_referrers.go). A set with no proxyRef inherits the gateway's
// defaultProxyRef, a pair the gateway's own admission already validates, so only an
// explicit proxyRef is checked here. A missing gateway or proxy admits the write
// (§H.7): the pair is re-checked from the arriving object's side when it is created.
// Read errors other than NotFound fail closed, like the label-uniqueness guard.
//
// old is nil on create. An update that leaves proxyRef and gatewayRef as stored
// binds no new pair and is not judged, so a pair stored before a rule tightened
// does not refuse an unrelated edit.
func (v *RunnerSetCustomValidator) validateProxyGitHubBypass(ctx context.Context, old, rs *agcv2.RunnerSet) error {
	key, ok := proxyRefKey(rs.Spec.ProxyRef, rs.Namespace)
	if v.reader == nil || !ok {
		return nil
	}
	if old != nil && old.Spec.GatewayRef.Name == rs.Spec.GatewayRef.Name {
		if oldKey, had := proxyRefKey(old.Spec.ProxyRef, old.Namespace); had && oldKey == key {
			return nil
		}
	}
	var gw agcv2.ActionsGateway
	if err := v.reader.Get(ctx, client.ObjectKey{Namespace: rs.Namespace, Name: rs.Spec.GatewayRef.Name}, &gw); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("cannot verify proxyRef %q against gateway %q's GitHub host: %w",
			rs.Spec.ProxyRef.Name, rs.Spec.GatewayRef.Name, err)
	}
	return validateGitHubHostAgainstProxy(ctx, v.reader, rs.Namespace, rs.Spec.ProxyRef,
		"spec.proxyRef", gitHubURLHost(gw.Spec.GitHubURL))
}

// gitHubHostWarnings warns when the EgressProxy this set's workers egress through
// leaves its gateway's GitHub host out: the proxyRef, or the gateway's
// defaultProxyRef where the set names none. It runs on every create and update, a
// stored binding included, and a missing gateway or a failed read drops the warning
// rather than refusing the write.
func (v *RunnerSetCustomValidator) gitHubHostWarnings(ctx context.Context, rs *agcv2.RunnerSet) admission.Warnings {
	if v.reader == nil {
		return nil
	}
	var gw agcv2.ActionsGateway
	if err := v.reader.Get(ctx, client.ObjectKey{Namespace: rs.Namespace, Name: rs.Spec.GatewayRef.Name}, &gw); err != nil {
		return nil
	}
	binding := proxyBinding{ref: rs.Spec.ProxyRef, field: "spec.proxyRef"}
	if binding.ref == nil {
		binding = proxyBinding{
			ref:   gw.Spec.DefaultProxyRef,
			field: fmt.Sprintf("spec.gatewayRef (ActionsGateway %q spec.defaultProxyRef)", gw.Name),
		}
	}
	return gitHubHostWarnings(ctx, v.reader, v.egressAllowlist, rs.Namespace, gitHubURLHost(gw.Spec.GitHubURL), []proxyBinding{binding})
}

// SetupRunnerSetWebhookWithManager registers the validating webhook for the
// namespaced RunnerSet. The manager's scheme must already include agcv2 (the
// GMC registers it at startup). The uncached API reader backs the sibling-uniqueness
// guard, matching the v1 ActionsGateway singleton webhook. priorityClasses is the
// shared platform PriorityClass allowlist priorityTiers are gated against;
// nil forbids every named class, the secure default. egressAllowlist backs the GitHub
// host warning.
func SetupRunnerSetWebhookWithManager(mgr ctrl.Manager, priorityClasses *allowlist.PriorityClassAllowlist, egressAllowlist *allowlist.EgressDestinationAllowlist) error {
	v := &RunnerSetCustomValidator{reader: mgr.GetAPIReader(), PriorityClasses: priorityClasses, egressAllowlist: egressAllowlist}
	if err := ctrl.NewWebhookManagedBy(mgr, &agcv2.RunnerSet{}).
		WithValidator(v).
		Complete(); err != nil {
		return fmt.Errorf("register RunnerSet webhook: %w", err)
	}
	return nil
}
