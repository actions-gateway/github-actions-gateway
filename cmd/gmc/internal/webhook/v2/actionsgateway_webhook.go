package v2

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"

	agcv2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/actions-gateway/github-actions-gateway/gmc/internal/allowlist"
	"github.com/actions-gateway/github-actions-gateway/gmc/internal/scalesetscope"
	"github.com/actions-gateway/github-actions-gateway/gmc/internal/webhook/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// +kubebuilder:webhook:path=/validate-actions-gateway-com-v2-actionsgateway,mutating=false,failurePolicy=fail,sideEffects=None,groups=actions-gateway.com,resources=actionsgateways,verbs=create;update,versions=v2,name=vactionsgateway-v2.kb.io,admissionReviewVersions=v1

// ActionsGatewayCustomValidator validates the v2 (actions-gateway.com) ActionsGateway
// kind. It gates spec.scheduling.priorityClassName — the priority class the AGC
// control-plane pod runs at — against the infra-only PriorityClass allowlist,
// rejects a gitHubURL whose host falls in a bound EgressProxy's noProxyCIDRs
// (the gateway is the object that binds the GitHub host, so a gateway write
// can assemble the GitHub-bypass pair from its side), rejects a gitHubURL whose
// GitHub scope would put two ScaleSet RunnerSets on one scale-set name (the
// same both-sides shape, since the gateway binds the scope the label is unique in),
// rejects a structurally malformed gitHubURL, and rejects creation in a reserved
// namespace (both via the shared validation package). A new gateway may not spell
// public GitHub www.github.com or api.github.com.
//
// +kubebuilder:object:generate=false
type ActionsGatewayCustomValidator struct {
	// InfraPriorityClasses is the infra-only PriorityClass allowlist
	// (--allowed-infra-priority-classes), disjoint from the worker allowlist. A
	// nil allowlist forbids every named class (the secure default), so only an
	// empty/unset spec.scheduling.priorityClassName passes.
	InfraPriorityClasses *allowlist.PriorityClassAllowlist

	// reader resolves the EgressProxies this gateway's gitHubURL host is bound to —
	// via its own defaultProxyRef and via the proxyRef of every RunnerSet under it —
	// for the noProxyCIDRs GitHub-bypass guard (noproxy_referrers.go), and the
	// cluster's ScaleSet claims for the label-uniqueness guard
	// (scaleset_scope.go). It is the manager's uncached API reader in production (wired
	// by SetupActionsGatewayWebhookWithManager). A nil reader disables both checks
	// and the GitHub host warning (direct-construction unit tests not exercising them).
	reader client.Reader

	// reservedNamespaces is the set of namespaces where a v2 ActionsGateway may
	// not be created: a gateway makes the GMC provision an AGC control
	// plane into its namespace, which must never land in kube-system/kube-public
	// or the GMC's own install namespace. Built by
	// SetupActionsGatewayWebhookWithManager from validation.ReservedNamespaces;
	// a nil set disables the guard (direct-construction unit tests not
	// exercising it).
	reservedNamespaces map[string]bool

	// egressAllowlist is the platform egress allowlist (--allowed-egress-fqdns) the
	// GitHub host warning judges the gateway's host against. A nil allowlist covers
	// nothing, as in the EgressProxy reconciler.
	egressAllowlist *allowlist.EgressDestinationAllowlist
}

// gitHubHostWarnings warns when an EgressProxy this gateway binds its GitHub host
// to leaves that host out: its defaultProxyRef, and the proxyRef of every RunnerSet
// under it. It runs on every create and update, a stored binding included, and a
// failed read drops the warning rather than refusing the write.
func (v *ActionsGatewayCustomValidator) gitHubHostWarnings(ctx context.Context, gw *agcv2.ActionsGateway) admission.Warnings {
	if v.reader == nil {
		return nil
	}
	bindings := []proxyBinding{{ref: gw.Spec.DefaultProxyRef, field: "spec.defaultProxyRef"}}
	var runnerSets agcv2.RunnerSetList
	if err := v.reader.List(ctx, &runnerSets, client.InNamespace(gw.Namespace)); err == nil {
		for i := range runnerSets.Items {
			rs := &runnerSets.Items[i]
			if rs.Spec.GatewayRef.Name == gw.Name && rs.Spec.ProxyRef != nil {
				bindings = append(bindings, proxyBinding{
					ref:   rs.Spec.ProxyRef,
					field: fmt.Sprintf("spec.githubURL (EgressProxy referenced by RunnerSet %q)", rs.Name),
				})
			}
		}
	}
	return gitHubHostWarnings(ctx, v.reader, v.egressAllowlist, gw.Namespace, gitHubURLHost(gw.Spec.GitHubURL), bindings)
}

// validateGitHubHostVsProxies rejects a gateway write whose gitHubURL host —
// a GitHub Enterprise Server host in particular — falls in the noProxyCIDRs of any
// EgressProxy the host is bound to: the gateway's own defaultProxyRef, plus the
// proxyRef of every RunnerSet targeting this gateway (those sets serve THIS
// gateway's GitHub host through THEIR proxy). The RunnerSet half closes the
// create-order gap: a RunnerSet+EgressProxy pair naming a not-yet-applied gateway
// admits unchecked on both sides (§H.7), so the arriving gateway is the first
// object that can see the conflict. Missing referents admit (§H.7); List errors
// fail closed.
//
// old is nil on create. An update judges only a defaultProxyRef it changes: the
// RunnerSet pairs are bound by each set's proxyRef and by gitHubURL, which is
// immutable (CRD CEL), so a gateway write cannot newly bind one, and a stored pair
// does not refuse an unrelated edit. An update that does change gitHubURL is judged
// as a create.
func (v *ActionsGatewayCustomValidator) validateGitHubHostVsProxies(ctx context.Context, old, gw *agcv2.ActionsGateway) error {
	if v.reader == nil {
		return nil
	}
	host := gitHubURLHost(gw.Spec.GitHubURL)
	if host == "" {
		return nil
	}
	hostBound := old == nil || old.Spec.GitHubURL != gw.Spec.GitHubURL
	checked := map[client.ObjectKey]bool{}
	if key, ok := proxyRefKey(gw.Spec.DefaultProxyRef, gw.Namespace); ok {
		checked[key] = true
		refBound := hostBound
		if !refBound {
			oldKey, had := proxyRefKey(old.Spec.DefaultProxyRef, old.Namespace)
			refBound = !had || oldKey != key
		}
		if refBound {
			if err := validateGitHubHostAgainstProxy(ctx, v.reader, gw.Namespace, gw.Spec.DefaultProxyRef, "spec.defaultProxyRef", host); err != nil {
				return err
			}
		}
	}
	if !hostBound {
		return nil
	}
	var runnerSets agcv2.RunnerSetList
	if err := v.reader.List(ctx, &runnerSets, client.InNamespace(gw.Namespace)); err != nil {
		// Fail closed: admitting an unverifiable gitHubURL/noProxyCIDRs pair is the
		// bypass this guards against.
		return fmt.Errorf("cannot verify gitHubURL host %q against RunnerSet-referenced EgressProxies: %w", host, err)
	}
	for i := range runnerSets.Items {
		rs := &runnerSets.Items[i]
		key, ok := proxyRefKey(rs.Spec.ProxyRef, rs.Namespace)
		if rs.Spec.GatewayRef.Name != gw.Name || !ok || checked[key] {
			continue
		}
		checked[key] = true
		refField := fmt.Sprintf("spec.githubURL (EgressProxy referenced by RunnerSet %q)", rs.Name)
		if err := validateGitHubHostAgainstProxy(ctx, v.reader, rs.Namespace, rs.Spec.ProxyRef, refField, host); err != nil {
			return err
		}
	}
	return nil
}

// validateScaleSetLabelsVsScope rejects a gateway write whose GitHub scope would put
// two ScaleSet RunnerSets on one scale-set name. The gateway is the object that
// binds the scope — the label lives on the RunnerSet — so this closes the create-order
// gap the way the GitHub-bypass guard's RunnerSet half does: a RunnerSet applied before its
// gateway has no resolvable scope and admits unchecked (§H.7), leaving the arriving
// gateway the first object that can see the conflict. Only this gateway's own
// referrers are judged; a collision between two sets elsewhere is not this write's to
// reject. gitHubURL is immutable (CRD CEL), so only create can introduce one — update
// re-checks as version-agnostic defense, matching validateGitHubHostVsProxies. List
// errors fail closed.
//
// claimUnchanged is true for an update that leaves gitHubURL alone. Such a write
// cannot create a collision, so it is judged on the scopes as written and a gateway
// stored under a public GitHub alias stays editable (scalesetscope.Claim.CollidesAsWritten).
func (v *ActionsGatewayCustomValidator) validateScaleSetLabelsVsScope(ctx context.Context, gw *agcv2.ActionsGateway, claimUnchanged bool) error {
	if v.reader == nil {
		return nil
	}
	scope := scalesetscope.GitHubScope(gw.Spec.GitHubURL)
	collides := scalesetscope.Claim.CollidesWith
	if claimUnchanged {
		scope = scalesetscope.GitHubScopeAsWritten(gw.Spec.GitHubURL)
		collides = scalesetscope.Claim.CollidesAsWritten
	}
	if scope == "" {
		return nil
	}
	inv, err := scalesetscope.Of(ctx, v.reader, &scalesetscope.PendingGateway{
		Key:       client.ObjectKey{Namespace: gw.Namespace, Name: gw.Name},
		GitHubURL: gw.Spec.GitHubURL,
	})
	if err != nil {
		return fmt.Errorf("cannot verify ScaleSet runnerLabel uniqueness for GitHub scope %q: %w", scope, err)
	}
	for i, mine := range inv.Claims {
		if mine.Namespace != gw.Namespace || mine.GatewayRef != gw.Name {
			continue
		}
		for j, other := range inv.Claims {
			if i == j || !collides(mine, other) {
				continue
			}
			// The holder is named only when it sits in this gateway's own namespace;
			// see scaleSetConflictError for why a cross-tenant one is not.
			return fmt.Errorf(
				"spec.githubURL binds GitHub scope %q, where RunnerSet %q in this namespace would claim "+
					"scale-set name %q — a name already claimed by another RunnerSet registered against that "+
					"scope; a ScaleSet set's FIRST runnerLabel is its scale-set name at GitHub, so the two "+
					"would drive one scale set, each acquiring the other's jobs. Give RunnerSet %q a distinct "+
					"first runnerLabel, or bind this gateway to a different GitHub org/enterprise/repo",
				scope, mine.Name, mine.Label, mine.Name)
		}
		if claimUnchanged {
			continue
		}
		if held, ok := inv.HeldAgainst(mine); ok {
			return fmt.Errorf("spec.githubURL binds GitHub scope %q, where RunnerSet %q in this namespace would take a name still held: %w",
				scope, mine.Name, scaleSetHeldError(mine, held))
		}
	}
	return nil
}

// validatePublicGitHubSpelling rejects a githubURL whose host is an alias of public
// GitHub (www.github.com or api.github.com, in any case, with or without a trailing
// dot). The scope guard folds an alias to github.com, so the rule is not what keeps
// two tenants apart; it keeps a new gateway off a spelling whose scale-set
// registration at GitHub is unmeasured. It runs on create, and on an update that
// changes githubURL, which the CRD's immutability CEL already refuses. An update that
// keeps githubURL is exempt, or a gateway stored under an alias would fail every edit.
func validatePublicGitHubSpelling(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || !scalesetscope.PublicGitHubAlias(strings.TrimSuffix(u.Hostname(), ".")) {
		return nil
	}
	return fmt.Errorf(
		"spec.githubURL host %q is an alias of public GitHub that a new ActionsGateway may not use; "+
			"write the host as github.com: %q",
		u.Hostname(), "https://github.com/"+strings.Trim(u.Path, "/"))
}

// ValidateCreate rejects a v2 ActionsGateway created in a reserved namespace, with a
// structurally malformed gitHubURL, with a gitHubURL that spells public GitHub by an
// alias, whose spec.scheduling.priorityClassName is
// not on the infra allowlist, whose gitHubURL host a bound EgressProxy's
// noProxyCIDRs would route around the proxy, or whose GitHub scope would put two
// ScaleSet RunnerSets on one scale-set name. It warns, and never rejects, when a bound
// EgressProxy leaves the gateway's GitHub host out (gitHubHostWarnings).
func (v *ActionsGatewayCustomValidator) ValidateCreate(ctx context.Context, obj *agcv2.ActionsGateway) (admission.Warnings, error) {
	if v.reservedNamespaces[obj.Namespace] {
		return nil, logRejection(ctx, "ActionsGateway", "create", obj.Namespace, obj.Name,
			fmt.Errorf("ActionsGateway may not be created in reserved namespace %q", obj.Namespace))
	}
	if err := validation.GitHubURL(obj.Spec.GitHubURL); err != nil {
		return nil, logRejection(ctx, "ActionsGateway", "create", obj.Namespace, obj.Name, err)
	}
	if err := validatePublicGitHubSpelling(obj.Spec.GitHubURL); err != nil {
		return nil, logRejection(ctx, "ActionsGateway", "create", obj.Namespace, obj.Name, err)
	}
	if err := validateSchedulingPriorityClass(obj.Spec.Scheduling, v.InfraPriorityClasses); err != nil {
		return nil, logRejection(ctx, "ActionsGateway", "create", obj.Namespace, obj.Name, err)
	}
	if err := v.validateGitHubHostVsProxies(ctx, nil, obj); err != nil {
		return nil, logRejection(ctx, "ActionsGateway", "create", obj.Namespace, obj.Name, err)
	}
	if err := v.validateScaleSetLabelsVsScope(ctx, obj, false); err != nil {
		return nil, logRejection(ctx, "ActionsGateway", "create", obj.Namespace, obj.Name, err)
	}
	return v.gitHubHostWarnings(ctx, obj), nil
}

// ValidateUpdate applies the same gates on update, so an existing gateway cannot be
// edited to name an off-allowlist infra PriorityClass — or to point defaultProxyRef
// (gitHubURL itself is immutable) at a proxy whose noProxyCIDRs exclude its GitHub
// host. The reserved-namespace guard is create-only (namespace is immutable), the
// public GitHub alias rule applies only when gitHubURL changes
// (validatePublicGitHubSpelling), and
// the structural gitHubURL check re-runs as version-agnostic defense even though
// the CRD's immutability CEL should make it unreachable on update. Deletion-only
// updates — deletionTimestamp set, spec unchanged — are admitted without
// re-validation (see validation.DeletionOnlyUpdate). The GitHub host warning
// repeats on every other update, an unchanged binding included.
func (v *ActionsGatewayCustomValidator) ValidateUpdate(ctx context.Context, oldObj, newObj *agcv2.ActionsGateway) (admission.Warnings, error) {
	if validation.DeletionOnlyUpdate(newObj, oldObj.Spec, newObj.Spec) {
		return nil, nil
	}
	if err := validation.GitHubURL(newObj.Spec.GitHubURL); err != nil {
		return nil, logRejection(ctx, "ActionsGateway", "update", newObj.Namespace, newObj.Name, err)
	}
	claimUnchanged := oldObj.Spec.GitHubURL == newObj.Spec.GitHubURL
	if !claimUnchanged {
		if err := validatePublicGitHubSpelling(newObj.Spec.GitHubURL); err != nil {
			return nil, logRejection(ctx, "ActionsGateway", "update", newObj.Namespace, newObj.Name, err)
		}
	}
	if err := validateSchedulingPriorityClass(newObj.Spec.Scheduling, v.InfraPriorityClasses); err != nil {
		return nil, logRejection(ctx, "ActionsGateway", "update", newObj.Namespace, newObj.Name, err)
	}
	if err := v.validateGitHubHostVsProxies(ctx, oldObj, newObj); err != nil {
		return nil, logRejection(ctx, "ActionsGateway", "update", newObj.Namespace, newObj.Name, err)
	}
	if !scaleSetScopeSettled(oldObj, claimUnchanged) {
		if err := v.validateScaleSetLabelsVsScope(ctx, newObj, claimUnchanged); err != nil {
			return nil, logRejection(ctx, "ActionsGateway", "update", newObj.Namespace, newObj.Name, err)
		}
	}
	return v.gitHubHostWarnings(ctx, newObj), nil
}

// scaleSetScopeSettled reports whether an update is exempt from the scale-set scope
// guard: it keeps gitHubURL, so it binds no new scope, and the GMC has written
// the stored gateway's status, so its update that gates provisioning already passed
// this webhook. Refusing such a write cannot undo a stored collision, and would
// let whoever created the other side freeze this gateway against its own edits. Status
// cannot be set on create (status subresource), so neither a finalizer set at create
// nor a restored object reaches the exemption: that refusal is what holds a raced
// gateway unprovisioned (05-security.md).
func scaleSetScopeSettled(oldObj *agcv2.ActionsGateway, claimUnchanged bool) bool {
	return claimUnchanged && oldObj.Status.ObservedGeneration > 0
}

// ValidateDelete is a no-op.
func (v *ActionsGatewayCustomValidator) ValidateDelete(_ context.Context, _ *agcv2.ActionsGateway) (admission.Warnings, error) {
	return nil, nil
}

// SetupActionsGatewayWebhookWithManager registers the validating webhook for the v2
// ActionsGateway kind, wired to the infra-only PriorityClass allowlist, the
// manager's uncached API reader for the noProxyCIDRs GitHub-bypass guard, and
// the reserved-namespace set — the GMC's own install namespace is read from
// the POD_NAMESPACE env var (populated by the Deployment via the downward API),
// matching the v1 webhook. egressAllowlist backs the GitHub host warning. The manager's scheme must already include agcv2
// (the GMC registers it at startup).
func SetupActionsGatewayWebhookWithManager(mgr ctrl.Manager, infraPriorityClasses *allowlist.PriorityClassAllowlist, egressAllowlist *allowlist.EgressDestinationAllowlist) error {
	v := &ActionsGatewayCustomValidator{
		InfraPriorityClasses: infraPriorityClasses,
		egressAllowlist:      egressAllowlist,
		reader:               mgr.GetAPIReader(),
		reservedNamespaces:   validation.ReservedNamespaces(os.Getenv("POD_NAMESPACE")),
	}
	if err := ctrl.NewWebhookManagedBy(mgr, &agcv2.ActionsGateway{}).
		WithValidator(v).
		Complete(); err != nil {
		return fmt.Errorf("register v2 ActionsGateway webhook: %w", err)
	}
	return nil
}
