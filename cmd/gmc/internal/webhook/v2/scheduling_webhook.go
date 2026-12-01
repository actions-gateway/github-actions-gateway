package v2

import (
	"fmt"

	agcv2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/actions-gateway/github-actions-gateway/gmc/internal/allowlist"
)

// validateSchedulingPriorityClass rejects a spec.scheduling.priorityClassName on an
// INFRA pod (the EgressProxy pool pod or the v2 ActionsGateway control-plane pod)
// that is not on the infra-only allowlist (--allowed-infra-priority-classes). That
// allowlist is disjoint from the worker-facing one, and priority is the one
// PodScheduling field behind a gate: docs/design/05-security.md § The two
// PriorityClass allowlists must stay disjoint.
//
// The empty string means the pod names no class and is always permitted, so an
// unset --allowed-infra-priority-classes forbids every named class without
// forbidding an unprioritized infra pod. A nil scheduling block, or a nil
// allowlist paired with an empty name, both pass.
func validateSchedulingPriorityClass(s *agcv2.PodScheduling, list *allowlist.PriorityClassAllowlist) error {
	if s == nil {
		return nil
	}
	name := s.PriorityClassName
	if list.AllowedPodPriorityClass(name) {
		return nil
	}
	return fmt.Errorf(
		"spec.scheduling.priorityClassName: %q is not in the platform infra allowlist %v; "+
			"a PriorityClass sets the scheduler's preemption order across the whole cluster, so the platform admin must "+
			"pre-create it and add it to the GMC --allowed-infra-priority-classes flag "+
			"(kept disjoint from the worker --allowed-priority-classes)",
		name, list.Names())
}
