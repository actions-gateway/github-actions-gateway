#!/usr/bin/env bash
# Bring the dogfood GKE cluster online and dispatch an isolated CI validation
# burst onto GAG. Ordinary push/PR CI is NOT re-routed — only the explicit
# workflow_dispatch runs below target GAG (opt-in model).
# See the GKE dogfood plan (indexed in docs/plan/README.md), Part D.
#
# Required env vars (export before running):
#   PROJECT   GCP project ID (e.g. actions-gateway-dogfood)
#   CLUSTER   GKE cluster name (e.g. gag-dogfood)
#   ZONE      GCP zone (e.g. us-east1-b)
#   REPO      GitHub repo slug (e.g. actions-gateway/github-actions-gateway)
#
# Optional env vars:
#   GAG_ROUTE_VARS=0  Leave the repository's routing variables untouched. A
#             workflow's GITHUB_TOKEN cannot write repository variables, so the
#             release gate sets this when it runs in CI; dispatches are
#             routed per run through the workflows' `runner` input either way.
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
# shellcheck source=scripts/lib/common.sh
source "${REPO_ROOT}/scripts/lib/common.sh"
# shellcheck source=scripts/dogfood/lib/pool.sh
source "${REPO_ROOT}/scripts/dogfood/lib/pool.sh"
# shellcheck source=scripts/dogfood/lib/gmc.sh
source "${REPO_ROOT}/scripts/dogfood/lib/gmc.sh"
# shellcheck source=scripts/dogfood/lib/runner-image.sh
source "${REPO_ROOT}/scripts/dogfood/lib/runner-image.sh"

# System pool sizing for the running state. One e2-standard-2 fits
# only one 500m tenant AGC beside the kube-system baseline, so at a fixed size
# the tenant AGCs race for nodes and a loser stays Pending indefinitely — when
# dogfoodss wins, the dogfood-agc rollout wait below times
# out and the caller exits 1. The size is therefore derived from the deployed
# ActionsGateways (lib/pool.sh) so adding a tenant grows the pool; SYSTEM_NODES
# pins it explicitly instead. dogfood/stop.sh still takes the pool to 0 at rest.
SYSTEM_POOL="${SYSTEM_POOL:-default-pool}"
SYSTEM_NODES="${SYSTEM_NODES:-}"

# Bounded poll for the GMC to create the AGC Deployment (120s at the defaults).
AGC_WAIT_POLLS="${AGC_WAIT_POLLS:-40}"
AGC_WAIT_INTERVAL="${AGC_WAIT_INTERVAL:-3}"

# wait_agc_rollout NS DEPLOYMENT — block until the GMC-provisioned AGC Deployment
# in NS has rolled out.
# Not a pod-label `kubectl wait`: that selector matches the outgoing ReplicaSet's
# terminating pod during a rollout, which never reaches Ready, so the wait
# consumes its whole timeout and kubectl reports EVERY selected pod as timed
# out, the healthy new one included. rollout status tracks only the new
# ReplicaSet. The GMC creates the Deployment asynchronously after the gateway
# CR is applied, and rollout status fast-fails "not found" before it exists, so
# poll for it first.
wait_agc_rollout() {
	local ns="$1" dep="deployment/$2" i
	for ((i = 0; i < AGC_WAIT_POLLS; i++)); do
		kubectl -n "${ns}" get "${dep}" >/dev/null 2>&1 && break
		sleep "${AGC_WAIT_INTERVAL}"
	done
	if ! kubectl -n "${ns}" get "${dep}" >/dev/null 2>&1; then
		echo "error: the GMC created no ${dep} in ${ns}." >&2
		kubectl -n "${ns}" get actionsgateway -o wide >&2 2>/dev/null || true
		kubectl -n "${ns}" get events --sort-by=.lastTimestamp >&2 2>/dev/null || true
		return 1
	fi
	kubectl -n "${ns}" rollout status "${dep}" --timeout=3m
}

# check_deployed_runner_image — fail when GitHub no longer sends jobs to the
# runner the gag-dogfood tenant's workers are pinned to.
check_deployed_runner_image() {
	local image
	if ! image="$(kubectl get runnertemplate.actions-gateway.com default -n gag-dogfood \
		-o jsonpath='{.spec.podTemplate.spec.containers[?(@.name=="runner")].image}')"; then
		echo "warning: could not read the deployed runner image, so its support date was not checked." >&2
		return 0
	fi
	if ! require_supported_runner_image "${image}"; then
		echo "  Re-run scripts/dogfood/setup.sh with DOGFOOD_RUNNER_IMAGE set to an image on a current runner." >&2
		return 1
	fi
}

# route_ci — set the runner label the opt-in dispatches consume, then dispatch
# the validation burst onto GAG, each run routed through its own `runner` input.
route_ci() {
	# Set the runner label the opt-in dispatches consume. This alone does NOT
	# route any push/PR CI — the migrated jobs read GAG_RUNNER only on a
	# workflow_dispatch run with target_gag=true.
	#
	# A single JSON *string*, not an array: the workflows evaluate
	# fromJSON(vars.GAG_RUNNER) into runs-on, and the ScaleSet RunnerSet
	# matches exactly one label: the scale set's own name. Must stay identical to
	# spec.runnerLabels[0] in setup.sh, or dispatches queue forever unmatched.
	if [[ "${GAG_ROUTE_VARS:-1}" != 0 ]]; then
		echo "Setting GAG runner label..."
		gh variable set GAG_RUNNER \
			--body '"gag-ci-scaleset"' \
			--repo "${REPO}"
	fi

	# Dispatch isolated validation bursts onto GAG. Scoped to these runs only —
	# other PRs, Dependabot, and push CI stay on GitHub-hosted runners.
	echo "Dispatching validation runs onto GAG (ref: main)..."
	gh workflow run unit-test.yml -f target_gag=true -f runner='"gag-ci-scaleset"' --ref main --repo "${REPO}"
	gh workflow run integration-test.yml -f target_gag=true -f runner='"gag-ci-scaleset"' --ref main --repo "${REPO}"

	echo "Done. Dispatched unit-test and integration-test onto GAG."
	echo "Watch: gh run list --workflow=unit-test.yml --repo ${REPO}"
}

main() {
	: "${PROJECT:?PROJECT must be set}"
	: "${CLUSTER:?CLUSTER must be set}"
	: "${ZONE:?ZONE must be set}"
	: "${REPO:?REPO must be set}"

	require_cmd gcloud "https://cloud.google.com/sdk/docs/install"
	require_cmd kubectl "https://kubernetes.io/docs/tasks/tools/"
	require_cmd gke-gcloud-auth-plugin \
		"https://cloud.google.com/kubernetes-engine/docs/how-to/cluster-access-for-kubectl#install_plugin"
	require_cmd gh "https://cli.github.com/"

	# Point kubectl at the dogfood cluster and fail closed if it is not the
	# active context, so the sizing read and the readiness waits never run
	# against another cluster.
	gke_get_credentials_and_verify "${PROJECT}" "${ZONE}" "${CLUSTER}"

	check_deployed_runner_image

	# Size the pool from the deployed tenant AGCs unless the operator
	# pinned SYSTEM_NODES. A pin below the derived need is honored but flagged —
	# the failure it causes (an AGC Pending forever) is otherwise silent.
	local needed
	needed="$(required_system_nodes)"
	if [[ -z "${SYSTEM_NODES}" ]]; then
		SYSTEM_NODES="${needed}"
	elif ((SYSTEM_NODES < needed)); then
		echo "warning: SYSTEM_NODES=${SYSTEM_NODES} is below the ${needed} node(s)" >&2
		echo "  the deployed tenant AGCs need — an AGC may stay Pending." >&2
	fi

	# --project/--zone are pinned per call so the resize never relies on the
	# active gcloud config; a resize to the current node count is a no-op, so
	# this is safe to re-run.
	echo "Scaling system pool (${SYSTEM_POOL}) to ${SYSTEM_NODES} node(s)..."
	gcloud container clusters resize "${CLUSTER}" \
		--project="${PROJECT}" \
		--node-pool="${SYSTEM_POOL}" --num-nodes="${SYSTEM_NODES}" --zone="${ZONE}" --quiet

	wait_for_gmc

	echo "Waiting for AGC pod..."
	wait_agc_rollout gag-dogfood dogfood-agc

	route_ci
}

[[ -n "${START_LIB_ONLY:-}" ]] || main "$@"
