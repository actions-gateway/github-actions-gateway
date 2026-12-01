# Shared GMC readiness helpers for the dogfood scripts. Source, don't execute:
#
#   REPO_ROOT="$(git rev-parse --show-toplevel)"
#   source "${REPO_ROOT}/scripts/dogfood/lib/gmc.sh"
#
# The GMC's validating webhooks fail closed, so each entrypoint that applies a
# v2 object waits here *after* its pool resize and *before* its apply: at rest
# the cluster sits at 0 nodes, and the resize is what gives the GMC and GKE's
# konnectivity agents a node. What an early apply reports instead:
# docs/operations/troubleshooting.md § "Applying Any v2 Object Fails With …".

# shellcheck shell=bash

# The Deployment serving the validating webhooks. One spelling, because three
# scripts had it four times between them and a rename would have missed some.
GMC_DEPLOYMENT="deployment/gmc-controller-manager"
GMC_NAMESPACE="gmc-system"

# GKE's own Deployment.
KONNECTIVITY_DEPLOYMENT="deployment/konnectivity-agent"
KONNECTIVITY_NAMESPACE="kube-system"

# gmc_ready [TIMEOUT] — 0 when the rollout is already complete within TIMEOUT
# (default 5s). Silent, and never fails the caller: it answers a question rather
# than asserting an outcome, so the caller decides what not-ready means.
gmc_ready() {
	kubectl rollout status "${GMC_DEPLOYMENT}" \
		--namespace "${GMC_NAMESPACE}" --timeout="${1:-5s}" >/dev/null 2>&1
}

# wait_for_gmc [TIMEOUT] — block until the rollout completes and a konnectivity
# agent is ready, failing the caller when either does not happen. TIMEOUT bounds
# each wait, and defaults to GMC_ROLLOUT_TIMEOUT, then to 5m.
#
# rollout status, not a pod-label `kubectl wait`: see start.sh's
# wait_agc_rollout. One ready agent, not the agents' rollout, so a replica that
# cannot schedule does not fail a bring-up. The API omits readyReplicas at
# zero, and a jsonpath wait with no value returns once the field is there.
wait_for_gmc() {
	local timeout="${1:-${GMC_ROLLOUT_TIMEOUT:-5m}}"
	echo "Waiting for the GMC rollout (it serves the validating webhooks)..."
	kubectl rollout status "${GMC_DEPLOYMENT}" \
		--namespace "${GMC_NAMESPACE}" --timeout="${timeout}" || return
	echo "Waiting for a konnectivity agent (it carries the API server's webhook calls)..."
	kubectl wait --namespace "${KONNECTIVITY_NAMESPACE}" \
		--for=jsonpath='{.status.readyReplicas}' "${KONNECTIVITY_DEPLOYMENT}" \
		--timeout="${timeout}"
}
