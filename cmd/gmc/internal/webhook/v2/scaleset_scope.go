package v2

import (
	"fmt"
	"time"

	"github.com/actions-gateway/github-actions-gateway/api/scalesetrecord"
	"github.com/actions-gateway/github-actions-gateway/gmc/internal/scalesetscope"
)

// This file holds the admission half of the ScaleSet label-uniqueness guard.
// The scope key, the claim, and the cluster-wide inventory live in scalesetscope,
// which the reconciler also reads to report a pair admission never saw; that
// package's doc comment carries why the scale-set name is scoped to the GitHub
// binding rather than the namespace, and why both admission paths consult the other
// side of the pair.
//
// List errors fail closed here, since admitting an unverifiable claim is the
// collision this prevents.

// scaleSetConflictError renders a claim collision for the tenant applying self. A
// holder in the applying object's own namespace is named — the tenant owns both
// objects. A holder in another namespace is not: the RunnerSet is tenant-authored, so
// naming it would disclose another tenant's namespace and object to anyone able to
// create a RunnerSet in their own. logRejection writes the full detail to the GMC log
// either way, so the platform admin keeps what the tenant is not told.
func scaleSetConflictError(self, holder scalesetscope.Claim) error {
	where := fmt.Sprintf("under gateway %q in namespace %q", self.GatewayRef, self.Namespace)
	if self.Scope != "" {
		where = fmt.Sprintf("against GitHub scope %q", self.Scope)
	}
	if holder.Namespace == self.Namespace {
		return fmt.Errorf(
			"ScaleSet runnerLabels[0] %q is already used by RunnerSet %q registered %s; "+
				"a ScaleSet set's FIRST runnerLabel is its scale-set name at GitHub, so two sets sharing it "+
				"would drive one scale set — pick a distinct first label (later labels may overlap freely)",
			self.Label, holder.Name, where)
	}
	return fmt.Errorf(
		"ScaleSet runnerLabels[0] %q is already claimed by another RunnerSet registered %s; "+
			"a ScaleSet set's FIRST runnerLabel is its scale-set name at GitHub, so two sets sharing it "+
			"would drive one scale set, each acquiring the other's jobs — pick a distinct first label "+
			"(ask your platform administrator which scale-set names that GitHub scope already holds)",
		self.Label, where)
}

// scaleSetHeldError refuses self a name that another gateway's RunnerSet gave up and
// still holds. It says when the name is free, and withholds a holder in another
// namespace as scaleSetConflictError does.
func scaleSetHeldError(self scalesetscope.Claim, held scalesetscope.HeldName) error {
	holder := "another RunnerSet"
	if held.Namespace == self.Namespace {
		holder = fmt.Sprintf("RunnerSet %q", held.Name)
	}
	when := "its gateway's controller has not started the retirement yet, so no end is set"
	if held.Deadline != nil {
		when = fmt.Sprintf("the retirement's deadline is %s, and the name is free %s after it at the latest",
			held.Deadline.UTC().Format(time.RFC3339), scalesetrecord.LapseAfter)
	}
	return fmt.Errorf(
		"ScaleSet runnerLabels[0] %q is being retired in GitHub scope %q by %s, and jobs queued on that name "+
			"would reach this set; %s. Pick a distinct first label, or retry then",
		self.Label, self.Scope, holder, when)
}
