#!/usr/bin/env bash
# Spin up the on-demand e2e tenant on GKE: scale the system pool up for the
# window, apply the selected worker-isolation overlay, and wait for the AGC.
# The system pool must already be running (dogfood/start.sh) and the one-time
# dogfood/e2e-setup.sh must have run. The AGC is on-demand because its ~500m
# CPU does not fit on the resting system pool beside the always-on tenants;
# e2e-stop.sh deletes it and scales the pool back (lib/pool.sh).
#
# Routing is NOT wired by default: the repo-wide vars.GAG_E2E_RUNNER routes
# EVERY e2e job, other sessions' PRs and merges included, onto this tenant for
# as long as it stays set. Route a single run through the workflows' `runner`
# dispatch input instead (what validate-release.sh does), or opt into the
# repo-wide window with E2E_ROUTE_VAR=1 for a standing dogfood soak. See
# docs/operations/release.md § "The legs the gate runs", step 2.
#
# Required env vars (export before running):
#   PROJECT      GCP project ID (e.g. actions-gateway-dogfood)
#   CLUSTER      GKE cluster name (e.g. gag-dogfood)
#   ZONE         GCP zone (e.g. us-east1-b)
#   REPO         GitHub repo slug (e.g. actions-gateway/github-actions-gateway)
#
# Optional:
#   E2E_ROUTE_VAR=1  Set vars.GAG_E2E_RUNNER to the scale set (repo-wide routing
#                window; e2e-stop.sh resets it). Default: leave routing alone
#                and print the run-scoped dispatch command instead.
#   REGISTRY_MIRROR_PERSISTENT=1
#                Render the PVC-backed registry-mirror overlay, keeping the
#                pull-through layer caches warm across e2e windows at the cost of
#                five continuously-billed disks. Default: ephemeral emptyDir
#                caches. See deploy/registry-mirror/README.md.
#   E2E_MIRROR_BACKEND
#                What the registry mirrors fetch through: "distribution" (the
#                default, each mirror fetches its upstream itself) or "dragonfly"
#                (the mirrors send their upstream traffic through a
#                Dragonfly seed peer, deploy/dragonfly-core/). Workers reach the same
#                five mirrors either way. Not combinable with
#                REGISTRY_MIRROR_PERSISTENT=1. Needs helm, which mints the
#                seed peer's CA. See deploy/registry-mirror/README.md.
#   E2E_DRAGONFLY_NODES=1
#                Also install the Dragonfly node client
#                (deploy/dragonfly-node/) on the e2e pool, so containerd pulls
#                worker images through a loopback dfdaemon that shares blobs
#                node to node. Needs E2E_MIRROR_BACKEND=dragonfly, whose
#                scheduler it shares. Restarts containerd on each e2e node it
#                lands on. e2e-stop.sh deletes it.
#   GMC_ROLLOUT_TIMEOUT
#                How long to wait for the GMC rollout that serves the validating
#                webhooks, and then for a konnectivity agent to carry the calls
#                to them (default: 5m each).
#   E2E_VARIANT  Worker-isolation overlay: "kata" (unprivileged kind in a Kata
#                micro-VM — the default, live-validated green) or
#                "dind" (privileged DinD — explicit opt-in fallback for
#                environments without nested virtualization, per the
#                secure-by-default rule), or "rootless-buildkit" (image builds
#                with no daemon, at PSA baseline), or "rootless-dind" (Docker
#                with no root on the node, at PSA baseline). Neither rootless
#                variant can run the e2e suite; each has its own workflow. Selects
#                deploy/dogfood-e2e/overlays/<variant>; they share one base,
#                so switching variants is re-running this script.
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

E2E_VARIANT="${E2E_VARIANT:-kata}"
E2E_MIRROR_BACKEND="${E2E_MIRROR_BACKEND:-distribution}"

# System pool sizing for the e2e window. 2 nodes was live-validated
# green with both always-on AGCs plus the on-demand e2e AGC (see
# the kata-on-gke plan's live-session findings, indexed in
# docs/plan/README.md). The effective size never drops below the derived
# running size, so
# with a third always-on tenant this resize cannot evict a tenant AGC.
SYSTEM_POOL="${SYSTEM_POOL:-default-pool}"
E2E_SYSTEM_NODES="${E2E_SYSTEM_NODES:-2}"

# enforce_mirror_only_egress — remove the allow-all `e2e-open-egress` policy when
# any overlay but dind is selected. Those ship no such policy, but an absent
# manifest is not a deletion: `kubectl apply -k` does not prune, and
# e2e-stop.sh leaves the tenant's NetworkPolicies standing. Left in place,
# every worker keeps open egress the manifests deny, and no gate off the
# cluster can see it. --ignore-not-found because it is usually already gone.
#
# The dind variant is untouched: that overlay OWNS the policy, and the apply
# above has just (re)created it.
enforce_mirror_only_egress() {
	[[ "${E2E_VARIANT}" != "dind" ]] || return 0
	echo "Removing any allow-all e2e-open-egress (${E2E_VARIANT} is mirror-only)..."
	kubectl delete networkpolicy e2e-open-egress \
		--namespace gag-dogfood-e2e --ignore-not-found
}

# warm_tun_node — get one e2e-pool node offering devic.es/tun before a job asks
# for it. The autoscaler cannot add the first one: on an empty pool it predicts a
# new node from the instance template, which knows nothing of a device a DaemonSet
# will register, so the worker would stay Pending.
warm_tun_node() {
	local pool=e2e timeout="${TUN_NODE_TIMEOUT:-600}" interval="${TUN_NODE_INTERVAL:-10}"
	local waited=0 offers
	if [[ "$(pool_node_count "${pool}")" == 0 ]]; then
		echo "Starting one ${pool}-pool node for the rootless Docker worker..."
		gcloud container clusters resize "${CLUSTER}" \
			--project="${PROJECT}" \
			--node-pool="${pool}" --num-nodes=1 --zone="${ZONE}" --quiet
	fi
	while :; do
		offers="$(kubectl get nodes -l "${NODEPOOL_LABEL}=${pool}" \
			-o jsonpath='{.items[*].status.allocatable.devic\.es/tun}')" || offers=""
		[[ "${offers}" == *[1-9]* ]] && return 0
		((waited < timeout)) || break
		echo "  waiting for a node to offer devic.es/tun (${waited}s of ${timeout}s)..."
		sleep "${interval}"
		waited=$((waited + interval))
	done
	echo "error: no ${pool}-pool node offers devic.es/tun after ${timeout}s; read the" >&2
	echo "       rootless-dind-node pods in gag-rootless-dind-nodes." >&2
	return 1
}

mirror_persistent() {
	[[ "${REGISTRY_MIRROR_PERSISTENT:-0}" == "1" || "${REGISTRY_MIRROR_PERSISTENT:-0}" == "true" ]]
}

# apply_dragonfly_backend — bring up the Dragonfly seed peer the mirrors fetch
# through, before the mirrors themselves: a registry container pings its
# upstream through the seed peer while starting and exits if it cannot.
#
# The CA is minted only when its Secret is absent, and the mirrors wait on the
# seed peer's `load registry cert success` log line, because dfdaemon fails open
# without it. Why each step: docs/operations/p2p-image-distribution.md § "The
# registry mirrors' seed peer". The waits are `rollout status`, not `wait
# --for=condition=Available`, which a just-restarted deployment still reports.
apply_dragonfly_backend() {
	echo "Applying the Dragonfly back end for the registry mirrors (Q539)..."
	kubectl apply -k "${REPO_ROOT}/deploy/dragonfly-core"
	kubectl apply -f "${REPO_ROOT}/deploy/registry-mirror/base/namespace.yaml"
	local minted=0
	if ! kubectl get secret dragonfly-proxy-ca --namespace gag-dragonfly >/dev/null 2>&1; then
		echo "  Minting the seed peer's CA..."
		helm template dragonfly-proxy-ca "${REPO_ROOT}/deploy/dragonfly-core/ca-chart" | kubectl create -f -
		minted=1
	fi
	local cert
	cert="$(kubectl get secret dragonfly-proxy-ca --namespace gag-dragonfly \
		-o jsonpath='{.data.ca\.crt}' | base64 --decode)"
	[[ "${cert}" == *"BEGIN CERTIFICATE"* ]] || {
		echo "error: secret gag-dragonfly/dragonfly-proxy-ca holds no ca.crt" >&2
		return 1
	}
	# $(...) strips the PEM's final newline; put it back so the two copies match.
	kubectl create configmap dragonfly-proxy-ca --namespace gag-registry-mirror \
		--from-literal=ca.crt="${cert}"$'\n' --dry-run=client -o yaml | kubectl apply -f -
	if ((minted)); then
		kubectl rollout restart deployment --namespace gag-dragonfly -l app=dragonfly,component=seed-client
		kubectl rollout restart deployment --namespace gag-registry-mirror -l app=registry-mirror
	fi
	echo "  Waiting for the scheduler and seed peer to be ready..."
	kubectl rollout status --namespace gag-dragonfly \
		deployment -l app=dragonfly --timeout=180s
	local seed_log
	seed_log="$(kubectl logs --namespace gag-dragonfly \
		-l app=dragonfly,component=seed-client --prefix --tail=-1)"
	[[ "${seed_log}" == *"load registry cert success"* &&
		"${seed_log}" != *"load registry cert failed"* ]] || {
		echo "error: the Dragonfly seed peer did not load proxy.registryMirror.cert, so it is" >&2
		echo "       not verifying upstream TLS; see deploy/dragonfly-core/seed-client.yaml" >&2
		return 1
	}
}

dragonfly_nodes() {
	[[ "${E2E_DRAGONFLY_NODES:-0}" == "1" || "${E2E_DRAGONFLY_NODES:-0}" == "true" ]]
}

# apply_dragonfly_nodes — the node client, after the mirrors and so after
# the scheduler it registers with. The DaemonSet targets the e2e pool, which is
# usually empty at this point: its pods land as the autoscaler adds nodes for
# the first jobs, racing those jobs' pulls, so the rollout below waits only for
# nodes already up. A pull that dfinit's containerd restart interrupts is
# retried by the kubelet.
apply_dragonfly_nodes() {
	echo "Applying the Dragonfly node client on the e2e pool (Q540)..."
	kubectl apply -k "${REPO_ROOT}/deploy/dragonfly-node"
	kubectl rollout status --namespace gag-dragonfly-node \
		daemonset/dragonfly-client --timeout=300s
}

# apply_registry_mirror — the in-cluster registry pull-through cache: one
# Distribution instance per upstream registry, plus the additive NetworkPolicy
# that gives workload pods their registry path. Applied here rather than in
# e2e-setup.sh so it shares the tenant's on-demand lifecycle; e2e-stop.sh
# scales the instances back to zero. Both overlays wire their clients to these
# instances (deploy/dogfood-e2e/base/mirror-wiring.yaml), so a worker on either
# needs them up: a route on dind, whose allow-all egress remains, and the whole
# of a worker's registry reach on Kata.
apply_registry_mirror() {
	# Ephemeral caches by default (emptyDir — $0 at rest, cold on the first pull
	# of each e2e window). Set REGISTRY_MIRROR_PERSISTENT=1 to render the
	# PVC-backed overlay, which keeps the layer caches warm across windows at the
	# cost of five continuously-billed disks. See deploy/registry-mirror/README.md.
	local overlay="${REPO_ROOT}/deploy/registry-mirror"
	if [[ "${E2E_MIRROR_BACKEND}" == "dragonfly" ]]; then
		apply_dragonfly_backend
		overlay="${REPO_ROOT}/deploy/registry-mirror/overlays/dragonfly"
		echo "Applying the in-cluster registry pull-through cache (ephemeral, Dragonfly back end)..."
	elif mirror_persistent; then
		overlay="${REPO_ROOT}/deploy/registry-mirror/overlays/persistent"
		echo "Applying the in-cluster registry pull-through cache (persistent PVCs)..."
	else
		echo "Applying the in-cluster registry pull-through cache (ephemeral)..."
	fi
	kubectl apply -k "${overlay}"
	echo "  Waiting for the mirror instances to be ready..."
	kubectl rollout status --namespace gag-registry-mirror \
		deployment -l app=registry-mirror --timeout=180s
}

# check_overlay_runner_image — fail when the selected overlay pins an image that
# is not published, or whose runner GitHub no longer sends jobs to.
check_overlay_runner_image() {
	local overlay="deploy/dogfood-e2e/overlays/${E2E_VARIANT}/kustomization.yaml" image
	image="$(awk '$1 == "value:" && $2 ~ /\/dogfood-e2e-runner:/ { print $2 }' "${REPO_ROOT}/${overlay}")"
	if [[ -z "${image}" ]]; then
		echo "error: ${overlay} pins no dogfood-e2e-runner image to check." >&2
		return 1
	fi
	if ! require_supported_runner_image "${image}"; then
		echo "  Pin an image on a current runner in ${overlay}." >&2
		return 1
	fi
	if ! require_published_image "${image}"; then
		echo "  ${overlay} pins it. Look at the dogfood-images run on main that should have pushed it." >&2
		return 1
	fi
}

main() {
	: "${PROJECT:?PROJECT must be set}"
	: "${CLUSTER:?CLUSTER must be set}"
	: "${ZONE:?ZONE must be set}"
	: "${REPO:?REPO must be set}"

	case "${E2E_VARIANT}" in
		dind|kata|rootless-buildkit|rootless-dind) ;;
		*)
			echo "error: E2E_VARIANT must be 'dind', 'kata', 'rootless-buildkit' or 'rootless-dind' (got '${E2E_VARIANT}')" >&2
			exit 1
			;;
	esac
	case "${E2E_MIRROR_BACKEND}" in
		distribution) ;;
		dragonfly)
			if mirror_persistent; then
				echo "error: E2E_MIRROR_BACKEND=dragonfly has no persistent overlay; unset REGISTRY_MIRROR_PERSISTENT" >&2
				exit 1
			fi
			require_cmd helm "https://helm.sh/docs/intro/install/"
			;;
		*)
			echo "error: E2E_MIRROR_BACKEND must be 'distribution' or 'dragonfly' (got '${E2E_MIRROR_BACKEND}')" >&2
			exit 1
			;;
	esac

	if dragonfly_nodes && [[ "${E2E_MIRROR_BACKEND}" != "dragonfly" ]]; then
		echo "error: E2E_DRAGONFLY_NODES=1 needs E2E_MIRROR_BACKEND=dragonfly, whose scheduler it shares" >&2
		exit 1
	fi

	require_cmd gh "https://cli.github.com/"
	require_cmd gcloud "https://cloud.google.com/sdk/docs/install"
	require_cmd kubectl "https://kubernetes.io/docs/tasks/tools/"
	require_cmd gke-gcloud-auth-plugin \
		"https://cloud.google.com/kubernetes-engine/docs/how-to/cluster-access-for-kubectl#install_plugin"

	check_overlay_runner_image

	# Pin the target cluster and fail closed if it is not the active context, so
	# the sizing read and the on-demand tenant apply never land on another
	# cluster.
	gke_get_credentials_and_verify "${PROJECT}" "${ZONE}" "${CLUSTER}"

	# Scale the system pool up for the e2e window so the on-demand AGC has room
	# to schedule, but never below the derived running size — with 3+
	# always-on tenants a resize to the bare e2e default would evict a tenant
	# AGC. The e2e AGC itself packs into the non-first nodes' headroom
	# (live-validated), so the derived size needs no extra node on top.
	# --project/--zone are pinned per call so the resize never relies on the
	# active gcloud config; a resize to the current node count is a no-op, so
	# this is safe to re-run.
	local nodes needed
	nodes="${E2E_SYSTEM_NODES}"
	needed="$(required_system_nodes)"
	((nodes >= needed)) || nodes="${needed}"
	echo "Scaling system pool (${SYSTEM_POOL}) to ${nodes} nodes for the e2e window..."
	gcloud container clusters resize "${CLUSTER}" \
		--project="${PROJECT}" \
		--node-pool="${SYSTEM_POOL}" --num-nodes="${nodes}" --zone="${ZONE}" --quiet

	# After the resize, which is what gives the GMC a node to schedule on, and
	# before the apply its validating webhooks admit.
	wait_for_gmc

	# Spin up the on-demand e2e tenant. Idempotent server-side apply of the
	# selected isolation overlay (namespace + quota + ClusterRunnerTemplate +
	# ActionsGateway + RunnerSet, plus the dind overlay's open-egress
	# NetworkPolicy). The GitHub App Secret is created out-of-band by
	# e2e-setup.sh and is NOT re-applied here. Applying the ActionsGateway is
	# what brings the per-tenant AGC pod up.
	echo "Spinning up the on-demand e2e tenant (v2 ${E2E_VARIANT} overlay)..."
	kubectl apply -k "${REPO_ROOT}/deploy/dogfood-e2e/overlays/${E2E_VARIANT}"

	enforce_mirror_only_egress

	echo "Waiting for the e2e gateway's AGC to become Ready..."
	kubectl wait --namespace gag-dogfood-e2e \
		--for=condition=Ready actionsgateway/dogfood-e2e --timeout=3m

	# After the AGC wait, which is the bring-up's verdict and should not queue
	# behind five image pulls, and before the routing block below, which is the
	# first point at which a job can reach this tenant.
	apply_registry_mirror
	if dragonfly_nodes; then
		apply_dragonfly_nodes
	fi
	# Last of the bring-up, so the autoscaler has the least time to take the idle
	# node back before a job lands on it.
	if [[ "${E2E_VARIANT}" == "rootless-dind" ]]; then
		warm_tun_node
	fi

	# ScaleSet routing: the v2 RunnerSet declares exactly one
	# runnerLabel (gag-ci-e2e), which is both the runs-on target and the
	# scale-set name registered at GitHub. Both routing paths resolve it through
	# fromJSON — the reusable workflow's `runner` input for a single dispatched
	# run, vars.GAG_E2E_RUNNER for the opt-in repo-wide window — so the value is
	# a single JSON string, not the old Classic multi-label array.
	if [[ "${E2E_ROUTE_VAR:-0}" == "1" ]]; then
		gh variable set GAG_E2E_RUNNER \
			--body '"gag-ci-e2e"' \
			--repo "${REPO}"
		echo "ALL e2e jobs now route to GAG (${E2E_VARIANT} runners on GKE) until"
		echo "e2e-stop.sh resets vars.GAG_E2E_RUNNER — including other sessions' PRs."
	else
		echo "Tenant is up (${E2E_VARIANT}). Routing left untouched — send a single run:"
		local workflow=e2e-test.yml
		case "${E2E_VARIANT}" in
			rootless-buildkit) workflow=rootless-build.yml ;;
			rootless-dind) workflow=rootless-docker.yml ;;
		esac
		echo "  gh workflow run ${workflow} --repo ${REPO} --ref main -f runner='\"gag-ci-e2e\"'"
		echo "(repo-wide routing is an explicit opt-in: re-run with E2E_ROUTE_VAR=1)"
	fi
	echo "e2e pool nodes will autoscale 0→2 as jobs arrive."
}

[[ -n "${E2E_START_LIB_ONLY:-}" ]] || main "$@"
