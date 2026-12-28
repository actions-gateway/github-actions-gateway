// Package scalesetscope holds the GitHub-scope half of the ScaleSet name-uniqueness
// guard: the scope key, the per-RunnerSet claim on a scale-set name, and the
// cluster-wide inventory both consumers read.
//
// A scale set's name is unique per GitHub config URL (the org, enterprise, or repo
// a gateway's githubURL names), not per namespace, so two ScaleSet RunnerSets
// claiming one first runnerLabel under gateways bound to one org drive a single
// scale set. That is the documented sharding topology (Appendix E.6), not only an
// adversarial one. See docs/design/05-security.md § Cross-tenant job acquisition
// via a shared scale-set name.
//
// Admission (cmd/gmc/internal/webhook/v2) rejects a write that would create a
// collision, from the RunnerSet side and from the ActionsGateway side. Reconcile
// (cmd/gmc/internal/controller) reports one that already exists.
//
// A RunnerSet whose gateway is not stored contributes no scope (§H.7). Errors are
// the caller's to interpret: admission fails closed, while reconcile leaves the
// last observed verdict standing.
package scalesetscope

import (
	"context"
	"fmt"
	"time"

	"github.com/actions-gateway/github-actions-gateway/api/scalesetrecord"
	agcv2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// GitHubScope is scalesetrecord.GitHubScope, the scope key the AGC compares by too.
func GitHubScope(raw string) string { return scalesetrecord.GitHubScope(raw) }

// PublicGitHubAlias is scalesetrecord.PublicGitHubAlias.
func PublicGitHubAlias(host string) bool { return scalesetrecord.PublicGitHubAlias(host) }

// GitHubScopeAsWritten is scalesetrecord.GitHubScopeAsWritten. Admission compares a
// claim an update leaves unchanged by this key, which keeps a pair stored under two
// spellings editable (see Claim.CollidesAsWritten).
func GitHubScopeAsWritten(raw string) string { return scalesetrecord.GitHubScopeAsWritten(raw) }

// Claim is one ScaleSet RunnerSet's claim on a scale-set name: the set's identity, the
// gateway it names, its first runnerLabel, and the GitHub scope that gateway binds ("" when
// the gateway is not stored). ScopeAsWritten is the same scope without the alias fold.
// Deleting is set when the RunnerSet is being deleted.
type Claim struct {
	Namespace      string
	Name           string
	GatewayRef     string
	Label          string
	Scope          string
	ScopeAsWritten string
	Deleting       bool
}

// HeldName is a scale-set name a RunnerSet's status still reserves. Its Claim carries
// the entry's name and scope, and the gateway the set names today.
type HeldName struct {
	Claim
	// Deadline is when the retirement ends, or nil when the AGC has not started its
	// clock yet.
	Deadline *metav1.Time
}

// CollidesWith reports whether two claims would drive one scale set at GitHub. The
// first labels must match, and then either claim shape suffices: the same gateway
// object — one scope whatever it resolves to, so this holds even before the gateway
// is applied — or the same resolved scope, which is what catches two gateways in
// different namespaces bound to one org. A set being deleted does not collide with
// another set of its own gateway, whose AGC hands the name over.
func (c Claim) CollidesWith(o Claim) bool {
	return c.collides(o, c.Scope, o.Scope)
}

// CollidesAsWritten is CollidesWith on the scopes as their gateways spell them, so two
// claims that differ only by a public GitHub alias do not collide. An update that
// changes neither the first label nor the gateway cannot create a collision, so
// admission judges it by this narrower test: a pair stored under two spellings stays
// editable, and neither tenant can block the other's unrelated edits by holding the
// alias. The reconciler reports that pair through CollidesWith.
func (c Claim) CollidesAsWritten(o Claim) bool {
	return c.collides(o, c.ScopeAsWritten, o.ScopeAsWritten)
}

func (c Claim) collides(o Claim, scope, otherScope string) bool {
	if c.Label != o.Label {
		return false
	}
	if c.sameGateway(o) {
		return !c.Deleting && !o.Deleting
	}
	return scope != "" && scope == otherScope
}

func (c Claim) sameGateway(o Claim) bool {
	return c.Namespace == o.Namespace && c.GatewayRef == o.GatewayRef
}

// PendingGateway carries the githubURL of a gateway under admission, which is not yet
// stored and so cannot be read back from the API.
type PendingGateway struct {
	Key       client.ObjectKey
	GitHubURL string
}

// Inventory is every ScaleSet claim in the cluster plus the gateway→scope lookup that
// places a claim whose own object is not yet stored.
type Inventory struct {
	Claims []Claim
	// Held is every name a status entry still reserves, live names included.
	Held   []HeldName
	Scopes map[client.ObjectKey]string
	// ScopesAsWritten is Scopes without the alias fold.
	ScopesAsWritten map[client.ObjectKey]string
}

// HeldAgainst returns the reserved name that stops c from newly taking its label, if
// any. A name held by the same set, or by another set of the same gateway, does not:
// one AGC serves both.
func (inv Inventory) HeldAgainst(c Claim) (HeldName, bool) {
	if c.Scope == "" {
		return HeldName{}, false
	}
	for _, h := range inv.Held {
		if h.Label != c.Label || h.Scope != c.Scope || h.sameGateway(c) ||
			(h.Namespace == c.Namespace && h.Name == c.Name) {
			continue
		}
		return h, true
	}
	return HeldName{}, false
}

// ScopeOf returns the GitHub scope bound by the named gateway in namespace, or ""
// when no such gateway is stored (§H.7).
func (inv Inventory) ScopeOf(namespace, gateway string) string {
	return inv.Scopes[client.ObjectKey{Namespace: namespace, Name: gateway}]
}

// ScopeAsWrittenOf is ScopeOf without the alias fold.
func (inv Inventory) ScopeAsWrittenOf(namespace, gateway string) string {
	return inv.ScopesAsWritten[client.ObjectKey{Namespace: namespace, Name: gateway}]
}

// Of reads every ActionsGateway and RunnerSet in the cluster and returns the ScaleSet
// claims among them, and the names their status still reserves. pending, when set,
// attributes a scope to a gateway being admitted so its referrers can be placed during
// its own admission.
//
// Both reads are cluster-wide, because the scale-set namespace at GitHub is: a
// namespace-scoped read cannot see the collision it is looking for. Whether they are
// cached is the caller's choice — admission passes the uncached API reader, since a
// just-created sibling may not be in the informer cache yet and admitting a colliding
// claim through a stale cache is exactly the race the guard exists to prevent, while
// the reconciler passes its cached client, which already watches both kinds and is
// reporting a persisted state rather than arbitrating a write.
func Of(ctx context.Context, reader client.Reader, pending *PendingGateway) (Inventory, error) {
	var gateways agcv2.ActionsGatewayList
	if err := reader.List(ctx, &gateways); err != nil {
		return Inventory{}, fmt.Errorf("list ActionsGateways: %w", err)
	}
	var sets agcv2.RunnerSetList
	if err := reader.List(ctx, &sets); err != nil {
		return Inventory{}, fmt.Errorf("list RunnerSets: %w", err)
	}

	scopes := make(map[client.ObjectKey]string, len(gateways.Items))
	asWritten := make(map[client.ObjectKey]string, len(gateways.Items))
	place := func(key client.ObjectKey, gitHubURL string) {
		if s := GitHubScope(gitHubURL); s != "" {
			scopes[key] = s
			asWritten[key] = GitHubScopeAsWritten(gitHubURL)
		}
	}
	for i := range gateways.Items {
		gw := &gateways.Items[i]
		place(client.ObjectKey{Namespace: gw.Namespace, Name: gw.Name}, gw.Spec.GitHubURL)
	}
	if pending != nil {
		place(pending.Key, pending.GitHubURL)
	}

	stored := make(map[types.UID]bool, len(gateways.Items))
	for i := range gateways.Items {
		stored[gateways.Items[i].UID] = true
	}
	gatewayStored := func(uid types.UID) bool { return stored[uid] }
	now := time.Now()

	inv := Inventory{Scopes: scopes, ScopesAsWritten: asWritten}
	for i := range sets.Items {
		rs := &sets.Items[i]
		for j := range rs.Status.ScaleSets {
			rec := &rs.Status.ScaleSets[j]
			if !scalesetrecord.Held(rec, rs.UID, gatewayStored, now) {
				continue
			}
			inv.Held = append(inv.Held, HeldName{
				Claim: Claim{
					Namespace:      rs.Namespace,
					Name:           rs.Name,
					GatewayRef:     rs.Spec.GatewayRef.Name,
					Label:          rec.Name,
					Scope:          GitHubScope(rec.GitHubURL),
					ScopeAsWritten: GitHubScopeAsWritten(rec.GitHubURL),
				},
				Deadline: rec.Deadline,
			})
		}
		if len(rs.Spec.RunnerLabels) == 0 {
			continue
		}
		inv.Claims = append(inv.Claims, Claim{
			Namespace:      rs.Namespace,
			Name:           rs.Name,
			GatewayRef:     rs.Spec.GatewayRef.Name,
			Label:          rs.Spec.RunnerLabels[0],
			Scope:          inv.ScopeOf(rs.Namespace, rs.Spec.GatewayRef.Name),
			ScopeAsWritten: inv.ScopeAsWrittenOf(rs.Namespace, rs.Spec.GatewayRef.Name),
			Deleting:       !rs.DeletionTimestamp.IsZero(),
		})
	}
	return inv, nil
}
