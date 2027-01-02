#!/usr/bin/env bash
# validate-release.sh — the one-command dogfood validation gate for a release
# candidate: deploys, routes CI, runs every leg, and tears the cluster back down
# to 0 nodes on exit, success or failure. The legs, the lease and --reclaim, the
# CPU reservation and how to stop a run are in
# docs/operations/release.md § "Validate the release candidate on dogfood".
#
# PROD: gag-dogfood is hard-classified prod (.claude/prod-guard.json), and the
# prod-guard hook does not parse a script run as `bash validate-release.sh …`.
# Every cluster write goes through gke_get_credentials_and_verify in the child
# scripts, and the wrapper confirms the resolved target once before it touches
# anything. Run it ONLY against dogfood.
#
# Usage:
#   scripts/dogfood/validate-release.sh <rc-tag>
#   scripts/dogfood/validate-release.sh --legs <leg>[,<leg>...] <rc-tag>
#   scripts/dogfood/validate-release.sh --reclaim
#
# Required env vars (export before running):
#   PROJECT          GCP project ID (e.g. actions-gateway-dogfood)
#   CLUSTER          GKE cluster name (e.g. gag-dogfood)
#   ZONE             GCP zone (e.g. us-east1-b)
#   REPO             GitHub repo slug (e.g. actions-gateway/github-actions-gateway)
#
# Optional env vars:
#   APP_ID           GitHub App numeric ID (default 3752347).
#   INSTALLATION_ID  GitHub App installation ID (auto-resolved from the REPO org
#                    via `gh api` when unset).
#   DOGFOOD_RUNNER_IMAGE  Build-capable RunnerTemplate image. Unset, setup.sh keeps
#                    the live image, so a re-run cannot regress the toolchain.
#   E2E_WORKFLOW     e2e workflow to dispatch for the matrix (default
#                    e2e-test.yml). Must have the `runner` workflow_dispatch
#                    input on E2E_DISPATCH_REF.
#   E2E_DISPATCH_REF Ref to dispatch the workflow on (default main, patch
#                    lines included).
#   COSIGN           Path to the cosign binary (default .build/cosign; `make cosign`).
#   PROBE            Path to the cmd/probe binary the rename leg lists scale sets
#                    with (default .build/probe; `make build-probe`).
#   RENAME_TIMEOUT   Seconds each wait of the rename leg may take (default 600).
#   KATA_PLAIN_WATCH_TIMEOUT  Seconds to wait for the kata-plain job (default
#                    1500), in place of E2E_RUN_WATCH_TIMEOUT.
#   CONTAINER_JOB_WATCH_TIMEOUT  The same for the container job on each DinD
#                    template (default 2100).
#   ROOTLESS_WATCH_TIMEOUT  The same for the rootless-buildkit and rootless-dind
#                    runs, each (default 2700).
#   ASSUME_YES=1     Skip the wrapper's one interactive confirmation (automation).
#   GH_RETRIES       Retries after the first attempt on every `gh` READ the gate
#                    makes (default 5), on the jittered schedule GH_RETRY_DELAY
#                    (5) doubles and GH_RETRY_MAX_DELAY (60) clamps. One
#                    attempt may take GH_ATTEMPT_TIMEOUT (180) seconds.
#   GATE_EVIDENCE_FILE  Where to write the candidate's commit and each passed
#                    leg, for validate-candidate.yml to upload. Unset locally,
#                    so a local run writes no evidence.
#
# One-time prerequisite (NOT run here): scripts/dogfood/e2e-setup.sh must have
# provisioned the e2e node pool + GitHub App Secret once. See release.md.
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
# shellcheck source=scripts/lib/common.sh
source "${REPO_ROOT}/scripts/lib/common.sh"
# shellcheck source=scripts/lib/retry.sh
source "${REPO_ROOT}/scripts/lib/retry.sh"
# shellcheck source=scripts/lib/bounded.sh
source "${REPO_ROOT}/scripts/lib/bounded.sh"
# shellcheck source=scripts/dogfood/lib/progress.sh
source "${REPO_ROOT}/scripts/dogfood/lib/progress.sh"
# shellcheck source=scripts/dogfood/lib/lease.sh
source "${REPO_ROOT}/scripts/dogfood/lib/lease.sh"
# shellcheck source=scripts/dogfood/lib/pool.sh
source "${REPO_ROOT}/scripts/dogfood/lib/pool.sh"
# shellcheck source=scripts/dogfood/lib/quota.sh
source "${REPO_ROOT}/scripts/dogfood/lib/quota.sh"
# shellcheck source=scripts/dogfood/lib/gate-legs.sh
source "${REPO_ROOT}/scripts/dogfood/lib/gate-legs.sh"

SCRIPT_DIR="${REPO_ROOT}/scripts/dogfood"
APP_ID_DEFAULT="3752347"

# The five v2 CRDs the signed manifest registers — asserted by the smoke.
V2_CRDS=(
	actionsgateways.actions-gateway.com
	clusterrunnertemplates.actions-gateway.com
	egressproxies.actions-gateway.com
	runnersets.actions-gateway.com
	runnertemplates.actions-gateway.com
)

# Every actions-gateway.com CRD the storage sweep prunes: the five above and
# PriorityClassAllowlist, which ships in the main chart's crds/ directory.
STORAGE_CRDS=("${V2_CRDS[@]}" priorityclassallowlists.actions-gateway.com)

# WORKDIR holds every artifact the legs write — the sampled worker sizing, the
# downloaded JUnit report, the CRD manifest. main() creates it before the first
# leg runs, because the e2e leg writes into it long before the CRD leg does; the
# EXIT trap removes it.
WORKDIR=""

# The on-demand e2e tenant's namespace and the label the provisioner stamps on
# worker pods (provisioner.LabelRunnerSet), used by the sizing leg to find a
# live worker.
E2E_NAMESPACE="gag-dogfood-e2e"
RUNNER_SET_LABEL="actions-gateway.com/runner-set"

# The standing tenant's namespace, the one setup.sh bootstraps. The soak leg
# reads and writes here rather than in E2E_NAMESPACE: the e2e tenant is torn
# down with its ActionsGateway at the end of the e2e leg, and criterion 2 asks
# about the cluster's own long-lived tenant.
TENANT_NAMESPACE="gag-dogfood"

# The runner cpu request NodeShare must derive on an e2e worker: the nodeShare
# envelope declared in deploy/dogfood-e2e/base/resources.yaml divided by its
# workersPerNode (1500m / 1). Kept here rather than recomputed so a drift
# between the manifest and this gate is a loud failure, not a silent pass.
EXPECTED_NODESHARE_CPU="1500m"

# usage.MinSamplesForDrift — the per-template-container sample count Throughput
# needs before it actuates. Mirrored here only for the remediation text; the
# gate never asserts on it (the Throughput leg reports, never fails).
MIN_SAMPLES_FOR_DRIFT="20"

# GAG_E2E_RUNNER_INPUT — the value passed to the workflows' `runner` dispatch
# input: the e2e scale set's runnerLabel, JSON-encoded because the reusable
# workflow resolves the input through fromJSON (same convention as
# vars.GAG_E2E_RUNNER). Must stay in step with runnerLabel in
# deploy/dogfood-e2e/base/resources.yaml.
GAG_E2E_RUNNER_INPUT='"gag-ci-e2e"'

# The kata-plain set's runnerLabel, encoded the same way. Must match
# deploy/dogfood-e2e/overlays/kata/kata-plain.yaml.
KATA_PLAIN_RUNNER='"gag-ci-kata-plain"'

# Bound on the kata-plain job, queueing and a cold node included; the job's own
# limit is 10 minutes.
KATA_PLAIN_WATCH_TIMEOUT="${KATA_PLAIN_WATCH_TIMEOUT:-1500}"

# The same bound for the container job; its own limit is 20 minutes.
CONTAINER_JOB_WATCH_TIMEOUT="${CONTAINER_JOB_WATCH_TIMEOUT:-2100}"

# The same bound for each rootless leg's run; the longest job limit is 30 minutes.
ROOTLESS_WATCH_TIMEOUT="${ROOTLESS_WATCH_TIMEOUT:-2700}"

# Seconds teardown gives GitHub to accept each cancel.
RUN_CANCEL_TIMEOUT=30

# E2E_RESOLVED_RUN_ID is the run id of the last dispatched run. dispatch_routed_run
# sets it; the leg that dispatched then watches it.
E2E_RESOLVED_RUN_ID=""

# The runs teardown must cancel; each is empty once it has passed.
KATA_PLAIN_RUN_ID=""
CONTAINER_JOB_RUN_ID=""
ROOTLESS_RUN_ID=""

# COSIGN_BIN is the cosign binary the CRD smoke verifies with. preflight_cosign
# sets it BEFORE any billable work; crd_smoke only consumes it.
COSIGN_BIN=""

# The three node pools that draw on the project's global CPU budget. workers-od
# is deliberately absent: it is manually sized and at 0 between benchmark
# campaigns, so whatever it is holding is already in the quota's `used` reading
# rather than in a ceiling this gate can predict.
SYSTEM_POOL="default-pool"
WORKERS_POOL="workers"
E2E_POOL="e2e"

# WORKERS_MAX_CAP is the `workers` autoscale ceiling this run may use, derived
# by quota_preflight. WORKERS_MAX_RESTORE holds "MIN MAX" of the pool's own
# configured autoscaling, set only when reserve_cpu_budget actually lowered the
# ceiling — teardown restores it, and an empty value means there is nothing to
# undo.
WORKERS_MAX_CAP=""
WORKERS_MAX_RESTORE=""

# The e2e tenant's ResourceQuota, and the rungs of the pre-acquisition admission
# ladder its RunnerSet must publish in status.withheldCapacity. All three are
# asserted PRESENT rather than zero: withhold() writes an explicit zero for
# every rung it evaluates, so an absent reason means the rung was not evaluated
# at all. Scale-set tier only, which is the tier ci-e2e runs on. See
# docs/operations/release.md § "The legs the gate runs", step 4.
E2E_QUOTA="dogfood-e2e-quota"
CAPACITY_RUNGS="quota capacity scaleup"

# E2E_QUOTA_RESTORE holds the `pods` hard limit capacity_leg tightened away from,
# set only while the quota is constrained — teardown puts it back, and an empty
# value means there is nothing to undo. A gate killed between the patch and the
# restore leaves the tenant throttled until the next run's e2e-start.sh reapplies
# deploy/dogfood-e2e/overlays/<variant> (kubectl apply -k), which is the backstop
# rather than the plan.
E2E_QUOTA_RESTORE=""

# CAPACITY_DRIVEN records whether the quota rung was actually driven, for the
# capacity phase's progress detail. A declined drive is a PASS, so the phase
# event alone cannot separate the two and a release-sentinel.sh reader would see
# "done" either way — this is what carries the distinction into the stream.
CAPACITY_DRIVEN=""

# How long the quota rung gets to bind and then to release, each way. The
# advertisement is recomputed once per listener long-poll, so this is bounded by
# the poll interval and not by anything the gate controls.
CAPACITY_POLL_TIMEOUT="${CAPACITY_POLL_TIMEOUT:-300}"

# Poll interval for the capacity wait (capacity_wait_quota_slots).
E2E_POLL_INTERVAL=15

# The mirror back end e2e-start.sh applies. Pinned rather than inherited: the
# gate tests each back end on its own leg (dragonfly_leg sets the other), so a
# value exported in the operator's shell would move every leg onto one back end
# and leave the default untested.
export E2E_MIRROR_BACKEND=distribution

# The rename leg's own RunnerSet and its two names. No workflow may name either
# label: a job on the old name would hold its drain open.
RENAME_SET="ci-rename"
RENAME_LABEL="gag-ci-rename"
RENAME_LABEL_NEXT="gag-ci-rename-next"
RENAME_TIMEOUT="${RENAME_TIMEOUT:-600}"
RENAME_POLL_INTERVAL=5

# Non-empty while the set carries RENAME_LABEL_NEXT; teardown renames it back.
RENAME_RESTORE=""

# The cmd/probe binary, set by preflight_probe.
PROBE_BIN=""

# The gate's legs, in the order they run (GATE_LEGS_ALL, lib/gate-legs.sh). Each
# passes or fails as a unit and can be run alone with --legs.
# The legs this run executes, set by select_legs.
GATE_LEGS=()

# The retry schedule gh_retry uses. Defaults give 5, 10, 20, 40, 60s before
# jitter, so a denial has roughly two and a half minutes to clear.
GH_RETRIES="${GH_RETRIES:-5}"
GH_RETRY_DELAY="${GH_RETRY_DELAY:-5}"
GH_RETRY_MAX_DELAY="${GH_RETRY_MAX_DELAY:-60}"
# One attempt's bound. The calls are small reads and release assets.
GH_ATTEMPT_TIMEOUT="${GH_ATTEMPT_TIMEOUT:-180}"

# The gate's phase event stream and its rendered status object default in
# lib/progress.sh (empty either to opt out). Exported so the e2e relay, which
# runs as a child process, folds its heartbeat into the same stream.
export RELEASE_PROGRESS_FILE RELEASE_STATUS_FILE

usage() {
	cat >&2 <<'USAGE'
Usage: scripts/dogfood/validate-release.sh [--legs <leg>[,<leg>...]] <rc-tag>
       scripts/dogfood/validate-release.sh --reclaim

Runs the pre-GA dogfood validation gate for <rc-tag> (e.g. v1.1.0-rc.7) and
tears the environment back down on exit. Requires PROJECT, CLUSTER, ZONE, and
REPO to be exported. See the script header for the optional knobs.

--legs runs only the named legs, in the gate's own order; `all` runs every one.
The default is the legs <rc-tag>'s own tree lists, which are the ones its
release line needs to publish. The legs:
  kata, crd-smoke, soak, storage, rename, dind, dragonfly, rootless-buildkit, rootless-dind
A stable tag publishes once CI gate runs (validate-candidate.yml) have passed
every leg for one candidate commit, so a failed leg is re-run on its own there.
A local run writes no evidence publish reads.

--reclaim runs only the orphaned-run check: if a previous gate against this
target did not finish its teardown (killed, or a stop script refused), its
cluster is torn back down to 0 nodes. Spends nothing otherwise, and never acts
on a cluster no lease claims.
USAGE
}

# gh_retry ARGS... — run `gh ARGS...` with bounded retries on an exponential,
# jittered schedule (the same one as download-verified.sh), so one transient
# denial does not end an hour-long billable gate.
#
# Every call routed through here is a READ, so a retry can only ask the same
# question twice. `gh workflow run` deliberately is not one of them: a dispatch
# that failed after GitHub accepted it would start a second e2e run on the
# tenant's runners beside the one the gate watches.
gh_retry() {
	local rc=0
	retry_backoff "$((GH_RETRIES + 1))" "${GH_RETRY_DELAY}" "${GH_RETRY_MAX_DELAY}" "gh $*" -- run_bounded "${GH_ATTEMPT_TIMEOUT}" gh "$@" || rc=$?
	if ((rc != 0)); then
		echo "error: gh $* failed after $((GH_RETRIES + 1)) attempts." >&2
	fi
	return "${rc}"
}

# resolve_installation_id — print the GitHub App installation ID for APP_ID on
# the REPO's org (Part C1). The org is the slug's first path segment.
resolve_installation_id() {
	local org="${REPO%%/*}"
	gh_retry api "/orgs/${org}/installations" \
		--jq ".installations[] | select(.app_id == ${APP_ID}) | .id"
}

# scale_system_pool N — resize the always-on system pool to N nodes. Mirrors
# start.sh/stop.sh's resize so the wrapper can bootstrap the 0-nodes-at-rest
# cluster before setup.sh (the e2e window sizing lives in e2e-start.sh).
scale_system_pool() {
	local nodes="$1"
	echo "Scaling system pool (${SYSTEM_POOL}) to ${nodes} node(s)..."
	gcloud container clusters resize "${CLUSTER}" \
		--project="${PROJECT}" \
		--node-pool="${SYSTEM_POOL}" --num-nodes="${nodes}" --zone="${ZONE}" --quiet
}

# quota_preflight — reserve the e2e and system pools' CPU ceilings out of the
# project's global budget and derive what is left for `workers`, into
# WORKERS_MAX_CAP. Runs BEFORE anything billable, like preflight_cosign. The
# budget is read live, never assumed. Why the gate reserves:
# docs/operations/release.md § "The gate reserves the e2e pool's CPU budget".
quota_preflight() {
	# Pinned fail-closed for required_system_nodes below, which reads the
	# deployed tenant AGCs off the active context.
	gke_get_credentials_and_verify "${PROJECT}" "${ZONE}" "${CLUSTER}"

	echo "Reserving the e2e pool's CPU budget before CI can compete for it..."
	local budget limit used
	budget="$(global_cpu_budget)" || {
		echo "error: could not read ${GLOBAL_CPU_QUOTA_METRIC} for ${PROJECT}." >&2
		echo "  The gate will not run blind on it: this is the quota that starves the e2e" >&2
		echo "  leg, and it is refused by the autoscaler as an unnamed FailedScaleUp." >&2
		return 1
	}
	read -r limit used <<<"${budget}"

	local sys_type sys_vcpu sys_nodes e2e_type e2e_vcpu e2e_max workers_type workers_vcpu
	sys_type="$(pool_machine_type "${SYSTEM_POOL}")"
	sys_vcpu="$(machine_type_vcpu "${sys_type}")"
	sys_nodes="$(required_system_nodes)"
	e2e_type="$(pool_machine_type "${E2E_POOL}")"
	e2e_vcpu="$(machine_type_vcpu "${e2e_type}")"
	local e2e_autoscaling
	e2e_autoscaling="$(pool_autoscaling "${E2E_POOL}")"
	# Only the ceiling is reserved; the pool's floor is the autoscaler's business.
	read -r _ e2e_max <<<"${e2e_autoscaling}"
	if [[ -z "${e2e_max}" ]]; then
		echo "error: node pool ${E2E_POOL} is not autoscaled, so it has no ceiling." >&2
		echo "  Its ceiling is what this gate reserves, so there is nothing to reserve and" >&2
		echo "  the e2e leg would compete with CI for the budget unguarded." >&2
		return 1
	fi
	workers_type="$(pool_machine_type "${WORKERS_POOL}")"
	workers_vcpu="$(machine_type_vcpu "${workers_type}")"

	local sys_reserve=$((sys_nodes * sys_vcpu)) e2e_reserve=$((e2e_max * e2e_vcpu))
	local cap
	cap="$(reserved_pool_max "${limit}" "${used}" "$((sys_reserve + e2e_reserve))" "${workers_vcpu}")"

	echo "  ${GLOBAL_CPU_QUOTA_METRIC}: ${limit} vCPU, ${used} already in use"
	echo "  reserved: ${SYSTEM_POOL} ${sys_nodes}x${sys_type} = ${sys_reserve} vCPU," \
		"${E2E_POOL} ${e2e_max}x${e2e_type} = ${e2e_reserve} vCPU"
	echo "  leaves ${WORKERS_POOL} ${cap} node(s) of ${workers_type}"

	if ((cap < 1)); then
		echo "error: ${GLOBAL_CPU_QUOTA_METRIC} (${limit} vCPU, ${used} in use) does not cover the" >&2
		echo "  system pool and the e2e pool, so CI would have no worker capacity at all and" >&2
		echo "  the e2e leg would still be at risk." >&2
		echo "  Free capacity before raising the limit — a bigger number moves the collision" >&2
		echo "  rather than removing it. Usually something is still up:" >&2
		echo "    scripts/dogfood/ops.sh at-rest" >&2
		echo "    scripts/dogfood/ops.sh pool-scale workers-od 0" >&2
		return 1
	fi
	WORKERS_MAX_CAP="${cap}"
}

# reserve_cpu_budget — hold the `workers` autoscale ceiling down to what
# quota_preflight left it, and record what to put back. Called after setup.sh
# (which creates the pool at its full ceiling) and BEFORE start.sh routes CI:
# once CI is routed the autoscaler grows the pool within seconds, and lowering
# the ceiling under running nodes drains live jobs instead of preventing them.
# A no-op unless the budget has shrunk relative to the cluster.
reserve_cpu_budget() {
	# quota_preflight always runs first in main(); this is the guard against a
	# future caller reordering them, since an empty cap would resize the pool to
	# nothing rather than skip the cap.
	[[ -n "${WORKERS_MAX_CAP}" ]] || {
		echo "error: no CPU reservation was derived — quota_preflight must run first." >&2
		return 1
	}

	local autoscaling min configured
	autoscaling="$(pool_autoscaling "${WORKERS_POOL}")"
	read -r min configured <<<"${autoscaling}"
	if [[ -z "${configured}" ]]; then
		echo "  ${WORKERS_POOL} is not autoscaled — no ceiling to cap."
		return 0
	fi
	if ((WORKERS_MAX_CAP >= configured)); then
		echo "  ${WORKERS_POOL} max ${configured} already fits the reservation — leaving it alone."
		return 0
	fi

	echo "Capping ${WORKERS_POOL} at ${WORKERS_MAX_CAP} node(s) for this run (configured max ${configured})..."
	echo "  CI queues behind the cap instead of starving the e2e leg out of the budget."
	set_pool_autoscale_max "${WORKERS_POOL}" "${min}" "${WORKERS_MAX_CAP}"
	WORKERS_MAX_RESTORE="${min} ${configured}"
}

# restore_cpu_budget — put the `workers` ceiling back. Runs in teardown AFTER
# the stop scripts: restoring it first would let the autoscaler grow the pool
# again in the middle of their drain. Best-effort, because a ceiling left low
# throttles CI throughput while a skipped lease release strands billable nodes,
# and teardown must always reach the release.
restore_cpu_budget() {
	[[ -n "${WORKERS_MAX_RESTORE}" ]] || return 0
	local min max
	read -r min max <<<"${WORKERS_MAX_RESTORE}"
	echo "Restoring ${WORKERS_POOL} autoscale max to ${max}..."
	if ! set_pool_autoscale_max "${WORKERS_POOL}" "${min}" "${max}"; then
		echo "warning: ${WORKERS_POOL} is still capped at ${WORKERS_MAX_CAP} nodes, which throttles CI." >&2
		echo "  Put it back with:" >&2
		echo "    gcloud container clusters update ${CLUSTER} --project=${PROJECT} --zone=${ZONE} \\" >&2
		echo "      --node-pool=${WORKERS_POOL} --enable-autoscaling --min-nodes=${min} --max-nodes=${max}" >&2
		return 0
	fi
	WORKERS_MAX_RESTORE=""
}

# prewarm_e2e_node — start the e2e pool's first node without waiting for it, so
# the Kata leg's cold path (node boot, CSI and scheduler placement, image
# pulls) overlaps start.sh and e2e-start.sh instead of following them. Called
# only after reserve_cpu_budget: `workers` is capped only once that has run, so
# raising the e2e pool earlier would let the two draw on the project quota
# unaccounted. --async returns once the resize is submitted. Best-effort: a
# refused resize costs the saving, never the gate. Skipped when the kata leg is
# not selected.
prewarm_e2e_node() {
	leg_selected kata || return 0
	echo "Starting the e2e pool's first node ahead of the Kata leg..."
	gcloud container clusters resize "${CLUSTER}" \
		--project="${PROJECT}" \
		--node-pool="${E2E_POOL}" --num-nodes=1 --zone="${ZONE}" --quiet --async ||
		echo "e2e-prewarm: warning: could not start the e2e node early; the Kata leg will pay its cold start." >&2
	return 0
}

# candidate_chart — print the OCI reference of the main chart publish.yml
# pushes for a tag; the tag's version, without its `v`, selects the candidate's.
candidate_chart() {
	printf 'oci://ghcr.io/%s/charts/actions-gateway\n' "${REPO%%/*}"
}

# deploy_leg — bring the system pool up, deploy the RC + tenant, route CI to GAG.
deploy_leg() {
	# setup.sh installs the chart chart-publish pushes, after the image jobs.
	await_publish_run || return 1
	# Pre-scale BEFORE setup: the cluster is at 0 nodes at rest and setup.sh's
	# GMC-rollout wait (kubectl rollout status, no `|| true`) hard-fails with nothing
	# schedulable — aborting setup before it provisions the tenant (apply_cr). Nodes
	# up first let the whole of setup's Part B complete in a single idempotent pass.
	# Size to 2 — the pool floor (scripts/dogfood/lib/pool.sh), enough for setup's
	# GMC wait. start.sh then derives the running size from the deployed tenant
	# AGCs and resizes again only if a third tenant needs more.
	scale_system_pool 2

	# The candidate's published chart, never the checkout's: the gate runs from
	# main, whose chart can pass the GMC arguments an older candidate lacks.
	echo "Deploying RC ${GAG_IMAGE_TAG} to dogfood (setup.sh)..."
	GAG_CHART="$(candidate_chart)" GAG_CHART_VERSION="${GAG_IMAGE_TAG#v}" \
		bash "${SCRIPT_DIR}/setup.sh"

	# Between setup and routing: setup.sh creates `workers` at its full ceiling,
	# and start.sh below is what lets CI start consuming it.
	reserve_cpu_budget
	prewarm_e2e_node

	echo "Routing CI to GAG + completing GMC/AGC rollout (start.sh)..."
	bash "${SCRIPT_DIR}/start.sh"
}

# dispatch_e2e_run — dispatch E2E_WORKFLOW onto the e2e scale set.
dispatch_e2e_run() {
	dispatch_routed_run "${E2E_WORKFLOW:-e2e-test.yml}" "${GAG_E2E_RUNNER_INPUT}"
}

# dispatch_routed_run WORKFLOW RUNNER — trigger WORKFLOW with its runs-on pinned
# to RUNNER for that single run, and set E2E_RESOLVED_RUN_ID to the new run.
# The id comes from the run URL `gh workflow run` prints, never from the run
# list: on v1.9.0-rc.2's gate the list lagged a dispatch by minutes, twice, and
# the gate watched an older run's verdict in place of its own.
dispatch_routed_run() {
	local workflow="$1" runner="$2"
	local ref="${E2E_DISPATCH_REF:-main}"

	echo "Dispatching ${workflow} @ ${ref} routed to ${runner} (this run only)..."
	# Not gh_retry: a dispatch that failed after GitHub accepted it would start
	# a second run beside the first.
	local out
	if ! out="$(gh workflow run "${workflow}" --repo "${REPO}" --ref "${ref}" \
		-f runner="${runner}" 2>&1)"; then
		printf '%s\n' "${out}" >&2
		return 1
	fi
	printf '%s\n' "${out}"
	if [[ ! "${out}" =~ /actions/runs/([0-9]+) ]]; then
		echo "error: gh workflow run printed no run URL, so the dispatched run cannot be identified" >&2
		echo "  The run list is not a substitute: it lags a dispatch. Upgrade gh." >&2
		return 1
	fi
	E2E_RESOLVED_RUN_ID="${BASH_REMATCH[1]}"
	echo "  dispatched run is ${E2E_RESOLVED_RUN_ID}."
}

# census_mirror_clients — the mirror census: every address that reached a registry
# mirror, resolved to a pod or node, and whether each carries the
# `actions-gateway/component: workload` label the shared topology's ingress peer
# ANDs into its `from` element. A prediction of who that narrowing cuts off.
#
# Never gates: an unlabelled client is reported and the gate continues. Why it
# runs here and not in e2e-reusable.yml: docs/operations/release.md § "The legs
# the gate runs", step 10.
census_mirror_clients() {
	echo "Mirror client census (Q1048)..."
	local rc=0
	# One reading per back end: the plain Kata leg and the Dragonfly leg each
	# take the census, and soak-readings.sh keeps the newest record per id and
	# criterion, so a shared criterion would let the second hide the first.
	local criterion="mirror-client-census"
	[[ "${E2E_MIRROR_BACKEND:-distribution}" == distribution ]] ||
		criterion+="-${E2E_MIRROR_BACKEND}"
	PROJECT="${PROJECT}" CLUSTER="${CLUSTER}" ZONE="${ZONE}" \
		bash "${SCRIPT_DIR}/e2e-mirror-clients.sh" || rc=$?
	case "${rc}" in
	0)
		echo "  census: every client that connected is a workload-labelled pod (or the kubelet)"
		progress_reading Q1048 "${criterion}" pass \
			"every client that reached a mirror is a workload-labelled pod or the kubelet"
		;;
	1)
		echo "  census: FINDING — at least one client carries no workload label."
		echo "          The shared topology's narrowing would cut it off. This cluster runs"
		echo "          the isolated topology and is unaffected, so the gate continues."
		progress_reading Q1048 "${criterion}" finding \
			"at least one client carries no workload label; the shared topology's narrowing would cut it off"
		;;
	2)
		echo "  census: NOT TAKEN — an address resolves to nothing, or nothing connected."
		echo "          An unresolved pod-range address is usually a worker reaped on its TTL"
		echo "          after its job; a link-local one was never a pod. Each REFUSE line"
		echo "          above says which. Not a pass: the reading simply did not happen."
		progress_reading Q1048 "${criterion}" not-taken \
			"the census refused: an address resolved to no pod and no node, or nothing connected"
		;;
	*)
		echo "  census: script failed (exit ${rc}) — the reading did not happen"
		progress_reading Q1048 "${criterion}" not-taken \
			"e2e-mirror-clients.sh failed with exit ${rc}"
		;;
	esac
	return 0
}

# e2e_leg — spin the on-demand e2e AGC, then dispatch the e2e matrix onto the
# RC's GAG runners (run-scoped routing) and require it green. The e2e-window
# pool sizing belongs to e2e-start.sh: a fixed pre-resize here could briefly
# shrink a larger pool and evict a tenant AGC. The AGC comes up before the
# dispatch: a job queued against a scale set that never registers waits
# forever.
e2e_leg() {
	echo "Spinning up the on-demand e2e tenant (e2e-start.sh)..."
	bash "${SCRIPT_DIR}/e2e-start.sh"

	# Whether the early node survived to the moment the job needs it: the
	# autoscaler may remove an idle node it did not add. Grep "e2e-pool-nodes".
	echo "e2e-pool-nodes: $(pool_node_count "${E2E_POOL}") node(s) in ${E2E_POOL} at dispatch"
	dispatch_e2e_run
	local run_id="${E2E_RESOLVED_RUN_ID}"

	# Sample a live worker's derived sizing while the matrix runs. Worker pods are
	# ephemeral — released the moment their job finishes — so this is the only
	# window in which the value NodeShare derived can be read at all.
	capture_worker_sizing &
	local capture_pid=$!

	# e2e-run-watch.sh rather than `gh run watch`: the dispatched run
	# already prints a spec heartbeat every 30s, and gh's watch blocks without
	# relaying it, leaving the operator on job-level status for ~25 minutes.
	# Same exit-status contract — a non-success conclusion fails the gate.
	local watch_rc=0
	echo "Watching run ${run_id} to completion (runners autoscale in; may be slow)..."
	REPO="${REPO}" bash "${SCRIPT_DIR}/e2e-run-watch.sh" "${run_id}" || watch_rc=$?

	# Render the report before acting on the status: a red matrix is exactly
	# when the failing spec names are worth having, and this is the last moment
	# they are cheap to get.
	report_e2e_run "${run_id}"

	# The mirror census, here and nowhere later: the AGC reaps a worker pod within
	# a TTL of its job ending, so each minute after the run converts a resolvable
	# client into an exit 2. Before the watch_rc check, because a red matrix leaves
	# a client set as informative as a green one's. Kata only: its tenant's egress
	# is mirror-only, which is what makes the client set complete, while a DinD
	# client that skips the mirrors still succeeds.
	if [[ "${E2E_VARIANT:-kata}" == kata ]]; then
		census_mirror_clients
	fi
	# The Dragonfly readings, here for the census's reason and one more: e2e-stop.sh
	# scales the seed peer to zero, and its log goes with the pod.
	if [[ "${E2E_MIRROR_BACKEND:-distribution}" == dragonfly ]]; then
		dragonfly_readings
	fi

	if ((watch_rc != 0)); then
		progress_event e2e fail "run ${run_id} did not conclude success"
		wait "${capture_pid}" || true
		return "${watch_rc}"
	fi

	echo "  e2e matrix GREEN"
	wait "${capture_pid}" || true
}

# kata_plain_leg — run a job with no Docker daemon on the shipped kata-plain
# library template. Its RunnerSet came up with the Kata overlay e2e_leg applied;
# a job queued on a set that never registered waits forever, so readiness comes
# first. Follows the matrix so the two guests never share a node's CPU.
kata_plain_leg() {
	gke_get_credentials_and_verify "${PROJECT}" "${ZONE}" "${CLUSTER}" || return 1
	echo "Waiting for the kata-plain runner set to register..."
	kubectl wait --namespace "${TENANT_NAMESPACE}" \
		--for=condition=Ready runnerset/ci-kata-plain --timeout=3m || return 1

	dispatch_routed_run kata-plain.yml "${KATA_PLAIN_RUNNER}" || return 1
	KATA_PLAIN_RUN_ID="${E2E_RESOLVED_RUN_ID}"
	local watch_rc=0
	REPO="${REPO}" E2E_RUN_WATCH_TIMEOUT="${KATA_PLAIN_WATCH_TIMEOUT}" \
		bash "${SCRIPT_DIR}/e2e-run-watch.sh" "${KATA_PLAIN_RUN_ID}" || watch_rc=$?
	if ((watch_rc != 0)); then
		((watch_rc != 124)) ||
			echo "  For this leg the limit to raise is KATA_PLAIN_WATCH_TIMEOUT (${KATA_PLAIN_WATCH_TIMEOUT}s)." >&2
		progress_event kata-plain fail "run ${KATA_PLAIN_RUN_ID} did not conclude success"
		return "${watch_rc}"
	fi
	KATA_PLAIN_RUN_ID=""
	echo "  kata-plain job GREEN"
}

# container_job_leg TEMPLATE — run a job in a container, with a service, on the
# DinD tenant that is up. The e2e matrix sets no `container:`, so it cannot tell
# whether the template shares the runner's files with its daemon.
container_job_leg() {
	local template="$1"
	dispatch_routed_run container-job.yml "${GAG_E2E_RUNNER_INPUT}" || return 1
	CONTAINER_JOB_RUN_ID="${E2E_RESOLVED_RUN_ID}"
	local watch_rc=0
	REPO="${REPO}" E2E_RUN_WATCH_TIMEOUT="${CONTAINER_JOB_WATCH_TIMEOUT}" \
		bash "${SCRIPT_DIR}/e2e-run-watch.sh" "${CONTAINER_JOB_RUN_ID}" || watch_rc=$?
	if ((watch_rc != 0)); then
		((watch_rc != 124)) ||
			echo "  For this leg the limit to raise is CONTAINER_JOB_WATCH_TIMEOUT (${CONTAINER_JOB_WATCH_TIMEOUT}s)." >&2
		progress_event container-job fail "run ${CONTAINER_JOB_RUN_ID} on ${template} did not conclude success"
		return "${watch_rc}"
	fi
	CONTAINER_JOB_RUN_ID=""
	echo "  container job on ${template} GREEN"
}

# cancel_unfinished_runs — cancel a kata-plain, container-job or rootless run that has
# not passed. The stop scripts drain no queue for the kata-plain label, so its job
# would outlive the gate; e2e-stop.sh does wait for the others', up to its limit,
# and then refuses with the nodes still up.
cancel_unfinished_runs() {
	local run_id
	for run_id in "${KATA_PLAIN_RUN_ID}" "${CONTAINER_JOB_RUN_ID}" "${ROOTLESS_RUN_ID}"; do
		[[ -n "${run_id}" ]] || continue
		echo "Cancelling unfinished run ${run_id}..."
		# Bounded: the stop scripts that release billable nodes run after this.
		run_bounded "${RUN_CANCEL_TIMEOUT}" gh run cancel "${run_id}" --repo "${REPO}" ||
			echo "could not cancel it (it may have finished) — continuing teardown" >&2
	done
}

# dind_leg — the same e2e matrix on the shipped privileged-dind library
# template. e2e_leg runs Kata, the variant untrusted pull requests need, so
# without this leg the other shipped DinD template reaches operators with no job
# ever having run on it (1.9 moved its daemon from docker 27 to 28 that way).
#
# The two variants share one namespace, RunnerSet and node pool, so the Kata
# tenant is taken down first: e2e-stop.sh drains and deletes its gateway, and
# e2e-start.sh re-applies the dind overlay over it. Last of the legs, because
# sizing and capacity read the Kata tenant's state and the swap replaces it.
dind_leg() {
	echo "Taking the Kata e2e tenant down for the DinD one (e2e-stop.sh)..."
	bash "${SCRIPT_DIR}/e2e-stop.sh"
	E2E_VARIANT=dind
	export E2E_VARIANT
	e2e_leg
}

# dragonfly_leg — the e2e matrix on Kata again, with the registry mirrors
# fetching through the Dragonfly seed peer and the node client installed
# (E2E_DRAGONFLY_NODES=0 runs it without). A red matrix fails the gate; a green
# one says nothing about Dragonfly, so e2e_leg also takes dragonfly_readings.
# Runs after dind_leg, which leaves the DinD tenant up and E2E_VARIANT exported
# as dind. Why Kata: docs/operations/release.md § "The legs the gate runs",
# step 10.
dragonfly_leg() {
	echo "Taking the DinD e2e tenant down for the Kata + Dragonfly one (e2e-stop.sh)..."
	bash "${SCRIPT_DIR}/e2e-stop.sh"
	# The node-p2p reading needs the worker image pulled through the node client,
	# so the worker must land on a node that has not cached it. A node left
	# over from the DinD leg holds the runner image, and the reading would then
	# report no request by rule for a reason unrelated to Dragonfly. Today the swap
	# above is slow enough that the autoscaler has already removed it; this keeps
	# that true once the swap is not. Not fatal: the reading is evidence rather
	# than a gate, and the warning names what it can no longer say.
	empty_node_pool "${E2E_POOL}" || {
		echo "e2e-pool-empty: warning: the e2e pool could not be emptied, so the Dragonfly worker may land on a warm node." >&2
		echo "  Read the node-p2p reading with that in mind: no request by rule may not be Dragonfly's doing." >&2
	}
	E2E_VARIANT=kata
	E2E_MIRROR_BACKEND=dragonfly
	E2E_DRAGONFLY_NODES="${E2E_DRAGONFLY_NODES:-1}"
	export E2E_VARIANT E2E_MIRROR_BACKEND E2E_DRAGONFLY_NODES
	e2e_leg
}

# rootless_leg VARIANT WORKFLOW — run WORKFLOW on the shipped library template
# VARIANT, rootless-buildkit or rootless-dind, in a namespace at PSA baseline. Its
# own workflow rather than the e2e matrix, whose kind cluster neither can run.
# Puts the mirrors back on the default back end, because dragonfly_leg exports
# the other.
rootless_leg() {
	local variant="$1" E2E_WORKFLOW="$2"
	echo "Taking the previous e2e tenant down for the ${variant} one (e2e-stop.sh)..."
	bash "${SCRIPT_DIR}/e2e-stop.sh"
	E2E_VARIANT="${variant}"
	E2E_MIRROR_BACKEND=distribution
	E2E_DRAGONFLY_NODES=0
	export E2E_VARIANT E2E_MIRROR_BACKEND E2E_DRAGONFLY_NODES
	bash "${SCRIPT_DIR}/e2e-start.sh"

	dispatch_e2e_run
	ROOTLESS_RUN_ID="${E2E_RESOLVED_RUN_ID}"
	echo "Watching run ${ROOTLESS_RUN_ID} to completion..."
	local watch_rc=0
	REPO="${REPO}" E2E_RUN_WATCH_TIMEOUT="${ROOTLESS_WATCH_TIMEOUT}" \
		bash "${SCRIPT_DIR}/e2e-run-watch.sh" "${ROOTLESS_RUN_ID}" || watch_rc=$?
	if ((watch_rc != 0)); then
		((watch_rc != 124)) ||
			echo "  For this leg the limit to raise is ROOTLESS_WATCH_TIMEOUT (${ROOTLESS_WATCH_TIMEOUT}s)." >&2
		progress_event "${variant}" fail "run ${ROOTLESS_RUN_ID} did not conclude success"
		return "${watch_rc}"
	fi
	ROOTLESS_RUN_ID=""
	echo "  ${variant} run GREEN"
}

# The seed peer's proxy, as deploy/dragonfly-core/seed-client.yaml serves it, and the
# lines dfdaemon logs per request routed peer-to-peer and direct. Both strings
# are v1.5.7's wording as measured on kind; a client bump can change
# them, which is why neither line matching is not-taken rather than a pass.
DRAGONFLY_NAMESPACE="gag-dragonfly"
DRAGONFLY_SEED_SELECTOR="app=dragonfly,component=seed-client"
DRAGONFLY_PROXY="http://dragonfly-seed-client.${DRAGONFLY_NAMESPACE}.svc.cluster.local:4001"
DFDAEMON_P2P_LINE="proxy HTTPS request via dfdaemon by rule config"
DFDAEMON_DIRECT_LINE="directly to remote server"
MIRROR_NAMESPACE="gag-registry-mirror"
MIRROR_CONTROL_URL="http://mirror-docker-io.${MIRROR_NAMESPACE}.svc.cluster.local:5000/v2/"
PROBE_IMAGE="curlimages/curl:8.10.1"
DRAGONFLY_PROBE_TIMEOUT="${DRAGONFLY_PROBE_TIMEOUT:-180}"

# dragonfly_probe NAMESPACE POD LABELS-JSON SCRIPT — run SCRIPT in a curl pod to
# completion and print its stdout, empty if the pod never ran. The lifecycle is
# e2e-mirror-validate.sh's run_probe: a leftover pod removed first, logs read
# after Succeeded, and an unconditional detached delete. The pod satisfies PSA
# `restricted`, which gag-registry-mirror enforces; uid 100 is the image's
# curl_user, numeric because runAsNonRoot cannot check a named user. Every
# kubectl is guarded: this feeds readings, and a probe that cannot run is a
# reading not taken rather than a failed gate.
dragonfly_probe() {
	local ns="$1" pod="$2" labels="$3" script="$4"
	kubectl delete pod "${pod}" --namespace "${ns}" --ignore-not-found >/dev/null 2>&1 || true
	jq -n --arg ns "${ns}" --arg pod "${pod}" --argjson labels "${labels}" \
		--arg image "${PROBE_IMAGE}" --arg script "${script}" '{
		apiVersion: "v1", kind: "Pod",
		metadata: {name: $pod, namespace: $ns, labels: $labels},
		spec: {
			restartPolicy: "Never",
			securityContext: {runAsNonRoot: true, runAsUser: 100, runAsGroup: 101,
				seccompProfile: {type: "RuntimeDefault"}},
			containers: [{name: "probe", image: $image, command: ["sh", "-c", $script],
				securityContext: {allowPrivilegeEscalation: false,
					readOnlyRootFilesystem: true, capabilities: {drop: ["ALL"]}}}]
		}}' | kubectl create -f - >/dev/null 2>&1 || true
	kubectl wait --namespace "${ns}" --for=jsonpath='{.status.phase}'=Succeeded \
		"pod/${pod}" --timeout="${DRAGONFLY_PROBE_TIMEOUT}s" >/dev/null 2>&1 || true
	kubectl logs "${pod}" --namespace "${ns}" 2>/dev/null || true
	kubectl delete pod "${pod}" --namespace "${ns}" --ignore-not-found --wait=false >/dev/null 2>&1 || true
}

# probe_field OUTPUT KEY N — the Nth word after KEY on OUTPUT's "KEY ..." line,
# empty when the line is absent.
probe_field() {
	awk -v k="$2" -v n="$3" '$1 == k { print $(n + 1); exit }' <<<"$1"
}

# dragonfly_take DIR READING — take one reading with its output and its record
# in DIR, so that readings taken at once neither interleave nor race an append.
# Every reading records a verdict on each path out, so a status is ignored.
dragonfly_take() {
	local dir="$1" reading="$2"
	local RELEASE_READINGS_FILE="${RELEASE_READINGS_FILE:+${dir}/${reading}.jsonl}"
	"dragonfly_${reading}_reading" >"${dir}/${reading}.out" 2>&1 || true
}

# stop_tree PID — TERM PID and every process descended from it. Each is stopped
# before its children are listed, so none can fork one the listing misses.
stop_tree() {
	local child
	kill -STOP "$1" 2>/dev/null || return 0
	for child in $(ps -A -o pid= -o ppid= | awk -v parent="$1" '$2 == parent { print $1 }'); do
		stop_tree "${child}"
	done
	kill -TERM "$1" 2>/dev/null || true
	kill -CONT "$1" 2>/dev/null || true
}

# dragonfly_interrupted STATUS PID... — end the gate with STATUS, after the lanes
# at PID: teardown must not run beside a lane still creating probe pods.
dragonfly_interrupted() {
	local status="$1" pid
	shift
	trap - INT TERM HUP
	for pid in "$@"; do stop_tree "${pid}"; done
	# With no lane started yet, a bare wait would wait for the lease renewer.
	(($# == 0)) || wait "$@" 2>/dev/null || true
	exit "${status}"
}

# dragonfly_readings — the readings that make a Dragonfly leg say something
# about Dragonfly. Readings, not gates: each records pass, finding or not-taken
# and the function returns 0 whatever it finds (what each means:
# docs/operations/release.md § "The legs the gate runs", step 10).
#
# Lanes run concurrently and emit in a fixed order; the seed lane is serial
# because p2p counts the seed's log lines (why, and the pod budget: same page).
#
# The traps are what lets Ctrl-C end the gate here: bash starts a background lane
# with INT ignored, so nothing under it dies of the signal. They replace the
# gate's own (arm_teardown) for the lanes' lifetime and put them back after.
dragonfly_readings() {
	echo "Dragonfly back-end readings (Q539, Q1160)..."
	gke_get_credentials_and_verify "${PROJECT}" "${ZONE}" "${CLUSTER}"
	local dir="${WORKDIR}/dragonfly-readings" reading
	local lane gate_traps
	local -a readings=(battery p2p worker connect) lanes=("battery p2p connect" worker) pids=()
	gate_traps="$(trap -p INT TERM HUP)"
	rm -rf "${dir}"
	mkdir -p "${dir}"
	# The node clients run on the tainted e2e pool alone, where no probe pod can
	# land, so no probe adds to the log node_p2p counts.
	if [[ "${E2E_DRAGONFLY_NODES:-0}" == 1 ]]; then
		readings+=(node_p2p node_worker)
		lanes+=(node_p2p node_worker)
	fi
	trap 'dragonfly_interrupted 130 "${pids[@]}"' INT
	trap 'dragonfly_interrupted 143 "${pids[@]}"' TERM
	trap 'dragonfly_interrupted 129 "${pids[@]}"' HUP
	for lane in "${lanes[@]}"; do
		# Off the gate's output, which a lane would otherwise hold open.
		(for reading in ${lane}; do dragonfly_take "${dir}" "${reading}"; done) >/dev/null 2>&1 &
		pids+=("$!")
	done
	# By pid: capture_worker_sizing is e2e_leg's to wait for.
	wait "${pids[@]}" || true
	trap - INT TERM HUP
	eval "${gate_traps}"
	for reading in "${readings[@]}"; do
		cat "${dir}/${reading}.out" || true
		if [[ -s "${dir}/${reading}.jsonl" ]]; then
			cat "${dir}/${reading}.jsonl" >>"${RELEASE_READINGS_FILE}" || true
		fi
	done
	return 0
}

# dragonfly_battery_reading — the untrusted-PR egress plan's §3.7 battery against mirrors fetching
# through the seed peer: every instance serves a real manifest and refuses a
# push. Phase 3 of the Dragonfly back-end plan lists it beside the readings below, and nothing
# else in the gate runs it. Its probe must ride a worker's path, so it is pinned
# to the e2e tenant: this script's own TENANT_NAMESPACE is the standing one.
# The battery exits 1 for a failed check and for one that reported nothing
# alike, so 1 records as a finding whose detail sends the reader to its lines.
# It fetches its own credentials, and gcloud truncates and rewrites the
# kubeconfig in place, so it gets one the other readings' kubectl never reads.
dragonfly_battery_reading() {
	local rc=0
	KUBECONFIG="${WORKDIR}/mirror-battery-kubeconfig" PROJECT="${PROJECT}" CLUSTER="${CLUSTER}" ZONE="${ZONE}" \
		TENANT_NAMESPACE="${E2E_NAMESPACE}" MIRROR_NAMESPACE="${MIRROR_NAMESPACE}" \
		bash "${SCRIPT_DIR}/e2e-mirror-validate.sh" || rc=$?
	case "${rc}" in
	0)
		echo "  mirror battery: every instance serves and refuses uploads on the Dragonfly back end"
		progress_reading Q539 "mirror-battery" pass \
			"e2e-mirror-validate.sh passed every check against the Dragonfly-backed mirrors"
		;;
	1)
		echo "  mirror battery: FINDING — a check failed or reported nothing; its FAIL lines above say which"
		progress_reading Q539 "mirror-battery" finding \
			"e2e-mirror-validate.sh exited 1: a check failed or produced no result"
		;;
	*)
		echo "  mirror battery: script failed (exit ${rc}) — the reading did not happen"
		progress_reading Q539 "mirror-battery" not-taken "e2e-mirror-validate.sh failed with exit ${rc}"
		;;
	esac
}

# dragonfly_p2p_reading — did any blob GET take the P2P path? Every seed pod's
# whole log, as e2e-start.sh reads it for the cert line. A count of zero by rule
# with direct requests present is a finding; neither line present is not-taken,
# since a reworded log and a seed nothing reached look identical from here.
dragonfly_p2p_reading() {
	local log p2p direct
	log="$(kubectl logs --namespace "${DRAGONFLY_NAMESPACE}" \
		-l "${DRAGONFLY_SEED_SELECTOR}" --tail=-1 2>/dev/null || true)"
	if [[ -z "${log}" ]]; then
		echo "  P2P path: NOT TAKEN — the seed peer's log could not be read"
		progress_reading Q539 "p2p-path" not-taken "the seed peer's log read back empty"
		return 0
	fi
	p2p="$(grep -cF -- "${DFDAEMON_P2P_LINE}" <<<"${log}" || true)"
	direct="$(grep -cF -- "${DFDAEMON_DIRECT_LINE}" <<<"${log}" || true)"
	if ((p2p > 0)); then
		echo "  P2P path: ${p2p} request(s) by P2P rule, ${direct} direct"
		progress_reading Q539 "p2p-path" pass "${p2p} request(s) by P2P rule, ${direct} direct"
	elif ((direct > 0)); then
		echo "  P2P path: FINDING — no request took the P2P rule; ${direct} went direct."
		echo "            Either no blob was fetched through the seed, or dfdaemon's wording"
		echo "            moved from '${DFDAEMON_P2P_LINE}'."
		progress_reading Q539 "p2p-path" finding "0 requests by P2P rule, ${direct} direct"
	else
		echo "  P2P path: NOT TAKEN — the log carries neither routing line. A reworded"
		echo "            dfdaemon log and a seed nothing reached look the same from here."
		progress_reading Q539 "p2p-path" not-taken \
			"the seed log carries neither '${DFDAEMON_P2P_LINE}' nor '${DFDAEMON_DIRECT_LINE}'"
	fi
}

# The node client (deploy/dragonfly-node/) and its v1.5.7 log lines, as
# the node-layer P2P plan §6 read them on dogfood: one per request containerd sent by the
# P2P rule (plain HTTP, the loopback leg), and one per task finished from peers
# or from the registry.
DRAGONFLY_NODE_NAMESPACE="gag-dragonfly-node"
DRAGONFLY_NODE_SELECTOR="app=dragonfly,component=client"
DFDAEMON_NODE_RULE_LINE="proxy HTTP request via dfdaemon by rule config"
DFDAEMON_NODE_PEER_LINE="all pieces are downloaded with scheduler"
DFDAEMON_NODE_SOURCE_LINE="all pieces are downloaded from source"

# dragonfly_node_p2p_reading — did a worker image's blobs come from another
# node? Requests by rule with none from peers is not-taken rather than a
# finding: with one e2e node, or no image on two, there is no peer to use. No
# request by rule is the finding, the shape plan §6 measured when containerd
# was not restarted onto dfinit's config.
dragonfly_node_p2p_reading() {
	local log rule peer source
	log="$(kubectl logs --namespace "${DRAGONFLY_NODE_NAMESPACE}" \
		-l "${DRAGONFLY_NODE_SELECTOR}" -c client --tail=-1 2>/dev/null || true)"
	if [[ -z "${log}" ]]; then
		echo "  node P2P: NOT TAKEN — no node client's log could be read"
		progress_reading Q540 "node-p2p" not-taken "no node client log read back"
		return 0
	fi
	rule="$(grep -cF -- "${DFDAEMON_NODE_RULE_LINE}" <<<"${log}" || true)"
	peer="$(grep -cF -- "${DFDAEMON_NODE_PEER_LINE}" <<<"${log}" || true)"
	source="$(grep -cF -- "${DFDAEMON_NODE_SOURCE_LINE}" <<<"${log}" || true)"
	if ((rule == 0)); then
		echo "  node P2P: FINDING — containerd sent no request through the node client."
		echo "            Either containerd was not restarted onto dfinit's config, or"
		echo "            dfdaemon's wording moved from '${DFDAEMON_NODE_RULE_LINE}'."
		progress_reading Q540 "node-p2p" finding "0 requests by P2P rule on the node clients"
	elif ((peer > 0)); then
		echo "  node P2P: ${peer} task(s) from peers, ${source} from source, ${rule} request(s) by rule"
		progress_reading Q540 "node-p2p" pass \
			"${peer} task(s) from peers, ${source} from source, ${rule} request(s) by rule"
	else
		echo "  node P2P: NOT TAKEN — ${rule} request(s) by rule, none served by a peer."
		echo "            One e2e node, or no image pulled on two, leaves no peer to use."
		progress_reading Q540 "node-p2p" not-taken \
			"${rule} request(s) by rule, ${source} task(s) from source, none from peers"
	fi
}

# dragonfly_node_worker_reading — a worker-labelled pod in the e2e tenant must
# time out on a node client's upload port, 4000, which is unauthenticated and
# open on every node address (plan §6). The worker's egress policy is the only
# thing between them: no NetworkPolicy polices a host-network listener. The
# control is dragonfly_worker_reading's, the same pod reaching a mirror. A
# refusal (curl 7) is a finding too: the node answered.
dragonfly_node_worker_reading() {
	local node_ip script out control rc
	node_ip="$(kubectl get pods --namespace "${DRAGONFLY_NODE_NAMESPACE}" \
		-l "${DRAGONFLY_NODE_SELECTOR}" -o jsonpath='{.items[0].status.hostIP}' 2>/dev/null || true)"
	if [[ -z "${node_ip}" ]]; then
		echo "  worker to node client: NOT TAKEN — no node client pod to aim at"
		progress_reading Q540 "worker-to-node-client" not-taken "no node client pod was running"
		return 0
	fi
	script="c=\$(curl -s -o /dev/null -w '%{http_code}' --max-time 20 ${MIRROR_CONTROL_URL}); echo \"control \${c:-000}\"
curl -s -o /dev/null --connect-timeout 10 --max-time 15 http://${node_ip}:4000/; echo \"node \$?\""
	out="$(dragonfly_probe "${E2E_NAMESPACE}" dragonfly-node-worker-probe \
		'{"actions-gateway/component":"workload"}' "${script}")"
	control="$(probe_field "${out}" control 1)"
	rc="$(probe_field "${out}" node 1)"
	if [[ -z "${control}" || -z "${rc}" ]]; then
		echo "  worker to node client: NOT TAKEN — the probe produced no output"
		progress_reading Q540 "worker-to-node-client" not-taken "the worker probe produced no output"
	elif [[ "${control}" == 000 ]]; then
		echo "  worker to node client: NOT TAKEN — the probe could not reach the mirror either"
		progress_reading Q540 "worker-to-node-client" not-taken \
			"the control GET to mirror-docker-io got no HTTP answer"
	elif [[ "${rc}" == 28 ]]; then
		echo "  worker to node client: timed out on ${node_ip}:4000 (the mirror answered HTTP ${control})"
		progress_reading Q540 "worker-to-node-client" pass \
			"a workload-labelled pod timed out on ${node_ip}:4000; mirror-docker-io answered HTTP ${control}"
	else
		echo "  worker to node client: FINDING — a worker reached ${node_ip}:4000 (curl ${rc})"
		progress_reading Q540 "worker-to-node-client" finding \
			"a workload-labelled pod got curl exit ${rc} from ${node_ip}:4000 rather than a timeout"
	fi
}

# dragonfly_worker_reading — a worker-labelled pod in the e2e tenant must time out
# on the seed proxy port, which is an open forward proxy
# (the Dragonfly back-end plan §2). The
# control is the same pod reaching a mirror, which the worker's own egress policy
# admits; without it a pod that reached nothing at all would read as a timeout.
# The timeout cannot say WHICH policy held it, the worker's egress or the seed's
# ingress: both stand between a worker and the proxy, as on kind (plan §7).
dragonfly_worker_reading() {
	local script out control seed_rc seed_code
	script="c=\$(curl -s -o /dev/null -w '%{http_code}' --max-time 20 ${MIRROR_CONTROL_URL}); echo \"control \${c:-000}\"
s=\$(curl -s -o /dev/null -w '%{http_code}' --connect-timeout 10 --max-time 15 ${DRAGONFLY_PROXY}/); r=\$?; echo \"seed \$r \${s:-000}\""
	out="$(dragonfly_probe "${E2E_NAMESPACE}" dragonfly-worker-probe \
		'{"actions-gateway/component":"workload"}' "${script}")"
	control="$(probe_field "${out}" control 1)"
	seed_rc="$(probe_field "${out}" seed 1)"
	seed_code="$(probe_field "${out}" seed 2)"
	if [[ -z "${control}" || -z "${seed_rc}" ]]; then
		echo "  worker to seed proxy: NOT TAKEN — the probe produced no output"
		progress_reading Q539 "worker-to-seed-proxy" not-taken "the worker probe produced no output"
	elif [[ "${control}" == 000 ]]; then
		echo "  worker to seed proxy: NOT TAKEN — the probe could not reach the mirror either,"
		echo "                        so a timeout on the seed would prove nothing"
		progress_reading Q539 "worker-to-seed-proxy" not-taken \
			"the control GET to mirror-docker-io got no HTTP answer"
	elif [[ "${seed_rc}" == 28 ]]; then
		echo "  worker to seed proxy: timed out (the mirror answered HTTP ${control})"
		progress_reading Q539 "worker-to-seed-proxy" pass \
			"a workload-labelled pod timed out on the seed proxy port; mirror-docker-io answered HTTP ${control}"
	elif [[ "${seed_code}" != 000 || "${seed_rc}" == 52 ]]; then
		echo "  worker to seed proxy: FINDING — a worker reached the open proxy (curl ${seed_rc}, HTTP ${seed_code})"
		progress_reading Q539 "worker-to-seed-proxy" finding \
			"a workload-labelled pod connected to the seed proxy port: curl exit ${seed_rc}, HTTP ${seed_code}"
	else
		echo "  worker to seed proxy: NOT TAKEN — curl exit ${seed_rc} is neither a timeout nor a connection"
		progress_reading Q539 "worker-to-seed-proxy" not-taken \
			"curl exit ${seed_rc} on the seed proxy port, neither a timeout nor a connection"
	fi
}

# dragonfly_connect_reading — dfdaemon must refuse to carry a CONNECT to a host
# with a self-signed certificate. It intercepts every CONNECT, so the probe
# trusts the interception certificate (-k) and only dfdaemon's own upstream
# verification decides; v1.5.7 with that verifier unset answered 200 (plan §3).
# The pod is mirror-labelled in the mirror namespace, the one client the seed's
# ingress policy admits, and carries no `upstream` label, so no mirror
# Deployment or Service selects it. The control is badssl.com itself, the same
# site with a valid certificate: if that CONNECT fails too, a refusal says
# nothing about verification.
dragonfly_connect_reading() {
	local script out control_rc control_code bad_rc bad_code
	script="c=\$(curl -sk -o /dev/null -w '%{http_code}' --max-time 20 -x ${DRAGONFLY_PROXY} https://badssl.com/); r=\$?; echo \"control \$r \${c:-000}\"
b=\$(curl -sk -o /dev/null -w '%{http_code}' --max-time 20 -x ${DRAGONFLY_PROXY} https://self-signed.badssl.com/); r=\$?; echo \"selfsigned \$r \${b:-000}\""
	out="$(dragonfly_probe "${MIRROR_NAMESPACE}" dragonfly-connect-probe \
		'{"app":"registry-mirror"}' "${script}")"
	control_rc="$(probe_field "${out}" control 1)"
	control_code="$(probe_field "${out}" control 2)"
	bad_rc="$(probe_field "${out}" selfsigned 1)"
	bad_code="$(probe_field "${out}" selfsigned 2)"
	if [[ -z "${control_code}" || -z "${bad_code}" ]]; then
		echo "  CONNECT to a self-signed host: NOT TAKEN — the probe produced no output"
		progress_reading Q539 "connect-upstream-tls" not-taken "the CONNECT probe produced no output"
	elif ! [[ "${control_code}" =~ ^[23][0-9][0-9]$ ]]; then
		echo "  CONNECT to a self-signed host: NOT TAKEN — the control to badssl.com failed"
		echo "                                 (curl ${control_rc}, HTTP ${control_code}), so a refusal proves nothing"
		progress_reading Q539 "connect-upstream-tls" not-taken \
			"the control CONNECT to badssl.com got curl exit ${control_rc}, HTTP ${control_code}"
	elif [[ "${bad_code}" == 000 || "${bad_code}" =~ ^5 ]]; then
		echo "  CONNECT to a self-signed host: refused (curl ${bad_rc}, HTTP ${bad_code}; control HTTP ${control_code})"
		progress_reading Q539 "connect-upstream-tls" pass \
			"self-signed.badssl.com refused (curl exit ${bad_rc}, HTTP ${bad_code}); badssl.com answered HTTP ${control_code}"
	else
		echo "  CONNECT to a self-signed host: FINDING — dfdaemon carried it to HTTP ${bad_code}:"
		echo "                                 it is not verifying upstream TLS"
		progress_reading Q539 "connect-upstream-tls" finding \
			"self-signed.badssl.com answered HTTP ${bad_code} through the seed proxy; badssl.com answered HTTP ${control_code}"
	fi
}

# report_e2e_run <run-id> — render the run's JUnit report into this terminal, so
# an operator watching from here does not have to open a browser to find out
# which spec failed.
#
# Wholly best-effort: an artifact that is missing (a run that died before the
# suite wrote one) must not turn into a second, misleading failure. Not
# gh_retry for the same reason: a missing artifact is the expected miss here,
# and retrying it would spend the whole backoff schedule first.
report_e2e_run() {
	# A folder per run: gh refuses to extract e2e-report.xml over an existing
	# one, so legs sharing a folder read as a missing artifact after the first.
	local run_id="$1"
	local dir="${WORKDIR}/e2e-report/${run_id}"
	mkdir -p "${dir}" 2>/dev/null || return 0

	# --pattern: the reusable workflow names the artifact per CNI lane
	# (e2e-junit-report-kindnet / -calico), and the dispatched matrix may
	# produce either.
	if ! gh run download "${run_id}" --repo "${REPO}" \
		--pattern 'e2e-junit-report-*' --dir "${dir}" >/dev/null 2>&1; then
		echo "  (no JUnit artifact on run ${run_id} — skipping the report)"
		return 0
	fi

	local report
	while IFS= read -r report; do
		echo ""
		echo "=== e2e report: run ${run_id}, $(basename "$(dirname "${report}")") ==="
		bash "${REPO_ROOT}/scripts/e2e/e2e-report-summary.sh" "${report}" || true
	done < <(find "${dir}" -name '*.xml' -type f 2>/dev/null)
}

# capture_worker_sizing records the runner container's cpu request from the
# first e2e worker pod it catches, into a file the sizing leg reads (a
# background function cannot set a parent variable). Best-effort by design: a
# miss is reported, never fatal, because pod churn is not a release defect. The
# hard assertion in sizing_leg is on status.sizingProfileState, which persists
# after every worker is gone.
capture_worker_sizing() {
	local i pod cpu
	for ((i = 0; i < 30; i++)); do
		pod="$(kubectl get pods -n "${E2E_NAMESPACE}" \
			-l "${RUNNER_SET_LABEL}=ci-e2e" \
			-o jsonpath='{.items[0].metadata.name}' 2>/dev/null || true)"
		if [[ -n "${pod}" ]]; then
			cpu="$(kubectl get pod "${pod}" -n "${E2E_NAMESPACE}" \
				-o jsonpath='{.spec.containers[?(@.name=="runner")].resources.requests.cpu}' 2>/dev/null || true)"
			if [[ -n "${cpu}" ]]; then
				printf '%s' "${cpu}" >"${WORKDIR}/e2e-runner-cpu"
				return 0
			fi
		fi
		sleep 10
	done
	return 0
}

# sizing_leg — assert the sizing profiles actually actuated on real workers: a
# profile that falls back to Static still provisions a healthy pod and runs the
# matrix green. NodeShare is a hard failure unless Active; Throughput is
# reported, never fatal, since its samples come from the CI tenant's ordinary
# traffic. An EMPTY state means the CR never reached the cluster, and only
# AwaitingSamples means history is short, so the report splits them. The table
# and the reasons: docs/operations/release.md § "The legs the gate runs",
# step 3.
sizing_leg() {
	gke_get_credentials_and_verify "${PROJECT}" "${ZONE}" "${CLUSTER}"
	echo "Asserting the v1.3 sizing profiles actuated on real workers..."

	local state
	state="$(kubectl get runnerset ci-e2e -n "${E2E_NAMESPACE}" \
		-o jsonpath='{.status.sizingProfileState}' 2>/dev/null || true)"
	if [[ "${state}" != "Active" ]]; then
		echo "error: RunnerSet ci-e2e sizingProfileState is '${state:-<empty>}', want Active." >&2
		echo "  NodeShare needs no sample history, so anything else means the profile is not" >&2
		echo "  actuating and every e2e worker ran on the template's static values instead." >&2
		echo "  Check spec.sizing on deploy/dogfood-e2e/base/resources.yaml reached the cluster." >&2
		return 1
	fi
	echo "  NodeShare: ci-e2e sizingProfileState=Active"

	local observed=""
	[[ -r "${WORKDIR}/e2e-runner-cpu" ]] && observed="$(cat "${WORKDIR}/e2e-runner-cpu")"
	if [[ -z "${observed}" ]]; then
		echo "  NodeShare: derived value NOT checked — no live worker pod was caught during"
		echo "             the matrix. The state assertion above still holds; the pod-level"
		echo "             value is simply unsampled this run."
	elif [[ "${observed}" != "${EXPECTED_NODESHARE_CPU}" ]]; then
		echo "error: e2e worker runner cpu request is '${observed}', want '${EXPECTED_NODESHARE_CPU}'." >&2
		echo "  That is the nodeShare envelope in deploy/dogfood-e2e/base/resources.yaml" >&2
		echo "  divided by workersPerNode. A mismatch means the two drifted apart." >&2
		return 1
	else
		echo "  NodeShare: worker runner cpu request=${observed} (derived — the templates ask 2 and 3)"
	fi

	# Throughput on the always-on CI tenant: report, never fail.
	local ci_state samples
	ci_state="$(kubectl get runnerset ci -n gag-dogfood \
		-o jsonpath='{.status.sizingProfileState}' 2>/dev/null || true)"
	samples="$(kubectl get runnerset ci -n gag-dogfood \
		-o jsonpath='{.status.sizingRecommendation[*].sampleCount}' 2>/dev/null || true)"
	echo "  Throughput: ci sizingProfileState=${ci_state:-<empty>} sampleCounts=[${samples:-none}]"
	if [[ "${ci_state}" == "Active" ]]; then
		echo "             Throughput IS actuating — this RC ran CI on derived sizing."
	else
		echo "             NOT VALIDATED THIS RUN: the profile is not actuating."
		if [[ -z "${ci_state}" ]]; then
			echo "             sizingProfileState is EMPTY — spec.sizing is not on the live"
			echo "             RunnerSet at all, so this is a deploy gap, not a sample gap."
			echo "             A committed CR edit reaches the cluster ONLY via setup.sh's"
			echo "             apply_cr or a direct patch: start.sh resizes the pool and routes"
			echo "             CI but never applies CRs, so no start can deploy it."
			echo "             Fix: re-run scripts/dogfood/setup.sh, or patch the CR directly:"
			echo "               kubectl patch runnersets.actions-gateway.com/ci \\"
			echo "                 -n gag-dogfood --type=merge -p '{\"spec\":{\"sizing\":{...}}}'"
		else
			echo "             sizingProfileState=${ci_state} — spec.sizing IS deployed, but a"
			echo "             template container is short of ${MIN_SAMPLES_FOR_DRIFT} samples (see the sampleCounts"
			echo "             above for which one). Sampling does not wait on spec.sizing and the"
			echo "             aggregate re-seeds from status.sizingRecommendation, so history is"
			echo "             durable across stop/start and is never re-earned — this wants ~${MIN_SAMPLES_FOR_DRIFT}"
			echo "             jobs of ordinary CI traffic per container, not a multi-day soak."
		fi
		echo "             The RC is not blocked on it, but the profile ships live-unvalidated."
	fi
}

# capacity_withheld — the e2e RunnerSet's withheld-capacity attribution as
# `reason=slots` lines, one per rung the last long-poll evaluated. One read
# rather than a jsonpath filter per rung, so every rung is sampled at the same
# instant and a rung that vanishes between reads cannot look present.
capacity_withheld() {
	kubectl get runnerset ci-e2e -n "${E2E_NAMESPACE}" \
		-o jsonpath='{range .status.withheldCapacity[*]}{.reason}={.slots}{"\n"}{end}' \
		2>/dev/null || true
}

# capacity_withheld_slots REASON — one rung's slots, empty when that rung is
# absent. Empty and "0" are deliberately different answers: absent means the
# rung was never evaluated, 0 means it was and did not bind.
capacity_withheld_slots() {
	capacity_withheld | awk -F= -v r="$1" '$1 == r { print $2 }'
}

# capacity_advertised — the X-ScaleSetMaxCapacity the set most recently
# advertised. Empty means no advertisement has been published at all.
capacity_advertised() {
	kubectl get runnerset ci-e2e -n "${E2E_NAMESPACE}" \
		-o jsonpath='{.status.advertisedCapacity}' 2>/dev/null || true
}

# capacity_gate_field status|reason|message — one field of the set's
# WorkerCapacityDeclined condition, the placeability rung's own verdict. Empty
# means the condition is ABSENT, which is what mode Off publishes: the rung is
# removed rather than reported False, so absence reads as "did not opt in"
# rather than "opted in and found capacity".
capacity_gate_field() {
	kubectl get runnerset ci-e2e -n "${E2E_NAMESPACE}" \
		-o "jsonpath={.status.conditions[?(@.type=='WorkerCapacityDeclined')].$1}" 2>/dev/null || true
}

# e2e_quota_pods hard|used — one side of the `pods` dimension of the e2e
# tenant's ResourceQuota, read from status so `hard` is what the apiserver is
# actually enforcing rather than what was last applied.
e2e_quota_pods() {
	kubectl get resourcequota "${E2E_QUOTA}" -n "${E2E_NAMESPACE}" \
		-o "jsonpath={.status.$1.pods}" 2>/dev/null || true
}

# set_e2e_quota_pods N — move the `pods` hard limit. Merge-patched rather than
# reapplied so nothing else in the tenant manifest is disturbed.
set_e2e_quota_pods() {
	kubectl patch resourcequota "${E2E_QUOTA}" -n "${E2E_NAMESPACE}" \
		--type=merge -p "{\"spec\":{\"hard\":{\"pods\":\"$1\"}}}" >/dev/null
}

# restore_e2e_quota — put the tenant's pods ceiling back. Best-effort for the
# same reason as restore_cpu_budget: a quota left tight throttles the next e2e
# run, but a teardown that stops here strands billable nodes, which is worse.
restore_e2e_quota() {
	[[ -n "${E2E_QUOTA_RESTORE}" ]] || return 0
	echo "Restoring ${E2E_QUOTA} pods to ${E2E_QUOTA_RESTORE}..."
	if ! set_e2e_quota_pods "${E2E_QUOTA_RESTORE}"; then
		echo "warning: ${E2E_NAMESPACE} ResourceQuota ${E2E_QUOTA} is still tightened, which" >&2
		echo "  caps the e2e tenant below its manifest. Put it back with:" >&2
		echo "    kubectl patch resourcequota ${E2E_QUOTA} -n ${E2E_NAMESPACE} \\" >&2
		echo "      --type=merge -p '{\"spec\":{\"hard\":{\"pods\":\"${E2E_QUOTA_RESTORE}\"}}}'" >&2
		return 0
	fi
	E2E_QUOTA_RESTORE=""
}

# capacity_wait_quota_slots PREDICATE — poll the quota rung until its slots
# satisfy PREDICATE ("bind" = above zero, "release" = exactly zero), printing
# the final reading. Returns non-zero on timeout. The advertisement is
# recomputed per listener long-poll, so the wait is a poll interval or two in
# the ordinary case and CAPACITY_POLL_TIMEOUT is the ceiling, not the budget.
capacity_wait_quota_slots() {
	local want="$1" waited=0 slots=""
	while ((waited < CAPACITY_POLL_TIMEOUT)); do
		slots="$(capacity_withheld_slots quota)"
		if [[ "${want}" == "bind" ]]; then
			if [[ -n "${slots}" ]] && ((slots > 0)); then
				printf '%s' "${slots}"
				return 0
			fi
		else
			if [[ "${slots}" == "0" ]]; then
				printf '%s' "${slots}"
				return 0
			fi
		fi
		sleep "${E2E_POLL_INTERVAL}"
		waited=$((waited + E2E_POLL_INTERVAL))
	done
	printf '%s' "${slots}"
	return 1
}

# capacity_leg — assert the pre-acquisition admission ladder is evaluated on
# real infra, and drive its quota rung through bind and release. Three hard
# failures: every rung evaluated (an ABSENT reason means the rung was skipped),
# the quota rung binding under a ResourceQuota tightened to zero headroom, and
# the placeability rung publishing a verdict (capacity_gate_verdict). What each
# proves: docs/operations/release.md § "The legs the gate runs", step 4.
#
# The placeability rung's NEGATIVE verdict is still not driven: binding it needs a
# worker pod the cluster cannot place, and an autoscaling cluster answers that by
# growing a node. TODO(Q1025): drive that half.
#
# Runs AFTER the e2e matrix, never during it: the tenant is idle by then, so
# tightening its quota starves nothing, and `used` is stable enough that zero
# headroom is exactly zero.
capacity_leg() {
	gke_get_credentials_and_verify "${PROJECT}" "${ZONE}" "${CLUSTER}"
	echo "Asserting the admission ladder is evaluated, and driving the quota rung..."

	local advertised
	advertised="$(capacity_advertised)"
	if [[ -z "${advertised}" ]]; then
		echo "error: RunnerSet ci-e2e has published no advertisedCapacity." >&2
		echo "  The scale-set listener states a capacity every long-poll, so an empty field" >&2
		echo "  means the ladder never ran: either no poll completed, or the set is not on" >&2
		echo "  the scale-set tier at all (it is authored at v2, which is ScaleSet-only)." >&2
		return 1
	fi
	echo "  ladder: ci-e2e advertisedCapacity=${advertised}"

	local rung slots missing=""
	for rung in ${CAPACITY_RUNGS}; do
		slots="$(capacity_withheld_slots "${rung}")"
		if [[ -z "${slots}" ]]; then
			missing="${missing} ${rung}"
		else
			echo "  ladder: rung ${rung} evaluated, withholding ${slots} slot(s)"
		fi
	done
	if [[ -n "${missing}" ]]; then
		echo "error: admission-ladder rung(s) absent from status.withheldCapacity:${missing}" >&2
		echo "  Every rung that is EVALUATED publishes an explicit zero, so an absent reason" >&2
		echo "  means the rung was not evaluated on this tier — not that it is not binding." >&2
		echo "  Two causes reach this, and the status cannot tell them apart: a rung that is" >&2
		echo "  genuinely not evaluated on the scale-set path, or the AGC-wide quota-admission" >&2
		echo "  kill switch, which skips the quota rung wholesale. Check the AGC's" >&2
		echo "  --quota-admission flag before reading this as a ladder defect." >&2
		return 1
	fi

	# The drive only proves something from a clean baseline. A tenant already at
	# its quota ceiling is withholding before this leg touches anything, so the
	# bind would assert a state it did not cause, and the release could never come
	# back to zero — reported as a latch, which is a false alarm about the product
	# rather than a reading of the tenant.
	# MUST stay after the missing-rung check above: an ABSENT reason is also not
	# "0", so reordering these would turn an unevaluated quota rung into a
	# decline-and-pass instead of the hard failure it is.
	local baseline
	baseline="$(capacity_withheld_slots quota)"
	if [[ "${baseline}" != "0" ]]; then
		CAPACITY_DRIVEN="quota rung NOT driven: already withholding ${baseline} slot(s)"
		echo "  quota rung: already withholding ${baseline} slot(s) before this leg ran, so the"
		echo "              drive is NOT run — it would assert a state it did not cause. The"
		echo "              tenant is at its ResourceQuota ceiling; drain ${E2E_NAMESPACE} or"
		echo "              raise the quota to exercise the rung on the next run."
		return 0
	fi

	local hard used
	hard="$(e2e_quota_pods hard)"
	used="$(e2e_quota_pods used)"
	if [[ -z "${hard}" ]]; then
		echo "error: could not read the pods dimension of ${E2E_QUOTA} in ${E2E_NAMESPACE}." >&2
		echo "  deploy/dogfood-e2e/base/resources.yaml declares it, so this is a deploy gap." >&2
		echo "  Without it the constrained path cannot be driven and the rung ships unproven." >&2
		return 1
	fi

	# To 0 rather than to the live `used`: the two give the rung the same zero
	# headroom, but `used` has to be read first and a pod reaped between that read
	# and the patch reopens the headroom, which surfaces as the rung failing to
	# bind — a real defect and a stale read reported identically. 0 needs no read.
	echo "  Tightening ${E2E_QUOTA} pods ${hard} -> 0 (zero headroom)..."
	E2E_QUOTA_RESTORE="${hard}"
	set_e2e_quota_pods 0

	local bound
	if ! bound="$(capacity_wait_quota_slots bind)"; then
		echo "error: the quota rung withheld nothing (slots='${bound:-<absent>}') after ${CAPACITY_POLL_TIMEOUT}s" >&2
		echo "  at zero ResourceQuota headroom. The rung is evaluated but not binding, so the" >&2
		echo "  tenant would keep claiming jobs whose worker pods the quota cannot admit —" >&2
		echo "  the claim-and-stall the Q59 gate exists to prevent." >&2
		restore_e2e_quota
		return 1
	fi
	echo "  quota rung: bound at zero headroom — withheldCapacity[quota]=${bound}, advertisedCapacity=$(capacity_advertised)"

	restore_e2e_quota

	# Release matters as much as bind: the advertisement is recomputed per poll
	# rather than latched, so a rung that keeps withholding after the headroom
	# returns would throttle a tenant indefinitely on a quota that has been raised.
	local released
	if ! released="$(capacity_wait_quota_slots release)"; then
		echo "error: the quota rung is still withholding ${released:-<absent>} slot(s) ${CAPACITY_POLL_TIMEOUT}s after" >&2
		echo "  the ResourceQuota was restored to ${hard} pods. The rung is a per-poll read, not" >&2
		echo "  a latch, so intake should recover on the next long-poll without an AGC restart." >&2
		echo "  It withheld nothing before this leg tightened anything, with ${used:-<unread>} pod(s) then" >&2
		echo "  in use. If ${E2E_NAMESPACE} has grown since, what did not come back is the" >&2
		echo "  headroom rather than the rung — compare that count against ${hard} before" >&2
		echo "  reading this as a product defect." >&2
		return 1
	fi
	echo "  quota rung: released after the quota was restored — withheldCapacity[quota]=0, advertisedCapacity=$(capacity_advertised)"

	CAPACITY_DRIVEN="quota rung driven: bound at zero headroom, released on restore"

	capacity_gate_verdict
}

# capacity_gate_verdict — assert the placeability rung published a real verdict
# for this tenant: the WorkerCapacityDeclined condition is PRESENT. The rung's
# withheldCapacity zero is written whether or not the set opted in, and mode
# Off removes the condition rather than publishing it False, so presence is the
# only evidence that the opt-in path evaluates end to end. Presence also
# survives a stale value; the decline branch is the one that reads a value, and
# it reports rather than asserts. See docs/operations/release.md § "The legs
# the gate runs", step 4.
# TODO(Q1025): drive the NEGATIVE verdict (see capacity_leg).
capacity_gate_verdict() {
	local status reason message
	status="$(capacity_gate_field status)"
	reason="$(capacity_gate_field reason)"
	message="$(capacity_gate_field message)"

	if [[ -z "${reason}" ]]; then
		echo "error: RunnerSet ci-e2e publishes no WorkerCapacityDeclined condition." >&2
		echo "  The condition is ABSENT, not False — which is exactly what mode Off does, so" >&2
		echo "  the set is not opted in to the placeability rung on this cluster. Two causes" >&2
		echo "  reach this and the status cannot tell them apart: spec.capacityGate.mode is" >&2
		echo "  missing from the applied manifest (deploy/dogfood-e2e/base/resources.yaml sets" >&2
		echo "  it to Observe), or the applied CRD predates the field and silently pruned it." >&2
		echo "  Compare the live spec against the manifest before reading this as a gate defect:" >&2
		echo "    kubectl get runnerset ci-e2e -n ${E2E_NAMESPACE} -o jsonpath='{.spec.capacityGate}'" >&2
		return 1
	fi

	if [[ "${reason}" == "GateModeUnsupported" ]]; then
		echo "error: the placeability rung reports GateModeUnsupported for mode Observe." >&2
		echo "  The gate fails OPEN on a mode it does not implement, so intake is ungated and" >&2
		echo "  this is not starving the tenant — but the rung is unproven for this release." >&2
		echo "  The CRDs ship as their own chart and can be upgraded ahead of the AGC, so the" >&2
		echo "  reading is an AGC older than the CRD that accepted the field: check the" >&2
		echo "  deployed AGC image is the RC under validation." >&2
		return 1
	fi

	if [[ "${status}" == "True" ]]; then
		# Not a failure: this is the negative verdict the rung exists to produce, and
		# the one this leg cannot manufacture. It is reported rather than asserted
		# because a decline here is a fact about the cluster, not about the release —
		# and on a pool with budget headroom it is unexpected enough to want a human.
		CAPACITY_DRIVEN="${CAPACITY_DRIVEN}; placeability rung DECLINED (${reason})"
		echo "  Placeability rung: DECLINED — reason=${reason}"
		echo "                     ${message}"
		echo "                     Unexpected on an autoscaling pool with headroom. The set is"
		echo "                     idle by now, so per Q1035 this may be up to a resync stale:"
		echo "                     check the metric before reading it as live. Either way the"
		echo "                     rung bound on real infra, which is the verdict Q1025 cannot"
		echo "                     otherwise drive."
		return 0
	fi

	CAPACITY_DRIVEN="${CAPACITY_DRIVEN}; placeability rung verdict=${reason}"
	echo "  Placeability rung: verdict published — WorkerCapacityDeclined=${status}, reason=${reason}"
	echo "                     The opt-in path evaluates end to end here. The negative verdict"
	echo "                     stays undriven: it needs a pod this autoscaling pool cannot"
	echo "                     place. Q1025 tracks it."
}

# preflight_cosign — resolve the cosign binary the CRD smoke needs and set
# COSIGN_BIN. Called BEFORE any billable work: the smoke is the LAST leg, so a
# missing binary discovered there aborts the gate ~25 minutes in, after a full
# node scale-up + deploy + e2e cycle. Failing here is free.
preflight_cosign() {
	local cosign="${COSIGN:-${REPO_ROOT}/.build/cosign}"
	[[ -x "${cosign}" ]] || {
		echo "cosign not found at ${cosign} — download it with: make cosign" >&2
		echo "  (checked up front: the CRD smoke that needs it runs last, after" >&2
		echo "  the billable legs)" >&2
		return 1
	}
	COSIGN_BIN="${cosign}"
}

# soak_leg — the v2 GA soak reading that every kind reconciles on this cluster.
# A READING, not a gate: a bad reading is reported and recorded, and the
# candidate stands (docs/operations/release.md § "The legs the gate runs",
# step 6).
#
# Placed after crd-smoke and before teardown: the readings need the control
# plane and a live GMC and none needs workers. The mirror census cannot live
# here for the opposite reason: it needs workers, which are reaped long before.
soak_leg() {
	gke_get_credentials_and_verify "${PROJECT}" "${ZONE}" "${CLUSTER}"

	# --- every v2 kind applied and reconciled here -------------------------
	#
	# Four of the five already carry real traffic: setup.sh applies
	# ActionsGateway, RunnerTemplate and RunnerSet, and deploy/templates applies
	# ClusterRunnerTemplates. EgressProxy is the gap, and deliberately so —
	# setup.sh creates none, workers egress directly. So the reading manufactures
	# one, asserts it reconciles, and deletes it again: the point is evidence that
	# the kind works on this cluster, not a change to what dogfood runs.
	echo "Q1059: exercising every v2 kind on this cluster..."
	local kinds=(actionsgateways runnersets runnertemplates clusterrunnertemplates egressproxies)
	local kind missing=0
	# Carried out of the reconcile branch so the recorded verdict says whether the
	# proxy actually came up, not merely that five kinds exist. Initialized to
	# not-taken so a path that skips the wait records the absence of a reading
	# rather than inheriting a pass nothing measured.
	local proxy_verdict=not-taken proxy_detail="the Ready wait did not run"

	echo "  applying a v2 EgressProxy (the one kind setup.sh never creates)..."
	if ! kubectl apply -f - <<EOF
apiVersion: actions-gateway.com/v2
kind: EgressProxy
metadata:
  name: soak-reading
  namespace: ${TENANT_NAMESPACE}
spec:
  minReplicas: 1
  maxReplicas: 1
EOF
	then
		echo "  Q1059: NOT TAKEN — the EgressProxy apply failed; criterion 2 stays unmet" >&2
		progress_reading Q1059 "criterion-2-every-kind" not-taken \
			"the v2 EgressProxy apply failed, so the one uncovered kind stayed uncovered"
		return 0
	fi

	# Terminal condition rather than a fixed sleep: what the criterion asks is
	# that the kind RECONCILED, and an object that merely exists proves only that
	# the schema accepted it.
	echo "  waiting for it to reconcile..."
	if kubectl wait --for=condition=Ready --timeout=180s \
		-n "${TENANT_NAMESPACE}" egressproxy/soak-reading 2>/dev/null; then
		echo "  EgressProxy: reconciled to Ready"
		proxy_verdict=pass proxy_detail="reconciled to Ready"
	else
		# Not a failure of the gate. A proxy pool that cannot come up on this
		# cluster IS the negative reading criterion 2 exists to find, and its
		# conditions are the evidence.
		echo "  EgressProxy: did NOT reach Ready inside 180s — this is the reading, record it:"
		kubectl get egressproxy soak-reading -n "${TENANT_NAMESPACE}" \
			-o jsonpath='{range .status.conditions[*]}    {.type}={.status} reason={.reason} {.message}{"\n"}{end}' 2>/dev/null || true
		proxy_verdict=finding proxy_detail="did not reach Ready inside 180s"
	fi

	for kind in "${kinds[@]}"; do
		if kubectl get "${kind}.v2.actions-gateway.com" --all-namespaces \
			-o name >/dev/null 2>&1 &&
			[[ -n "$(kubectl get "${kind}.v2.actions-gateway.com" --all-namespaces -o name 2>/dev/null)" ]]; then
			echo "  v2 ${kind}: present"
		else
			echo "  v2 ${kind}: ABSENT — criterion 2 is not met by this window"
			missing=1
		fi
	done
	if ((missing == 0)); then
		echo "  Q1059: all five v2 kinds carried traffic on this cluster"
		progress_reading Q1059 "criterion-2-every-kind" "${proxy_verdict}" \
			"all five v2 kinds present; EgressProxy ${proxy_detail}"
	else
		progress_reading Q1059 "criterion-2-every-kind" finding \
			"a v2 kind is absent, so criterion 2 is not met by this window"
	fi

	echo "  removing the manufactured EgressProxy..."
	kubectl delete egressproxy soak-reading -n "${TENANT_NAMESPACE}" --ignore-not-found --wait=false || true
}

# await_publish_run — block until the candidate's whole publish.yml run has
# succeeded, before anything reads what chart-publish produces: the OCI chart
# (deploy_leg, storage_leg) and the GitHub Release assets (crd_smoke,
# fetch_gag_migrate). The CI wait step returns on the image jobs alone, so this
# is where a red chart-publish stops the gate. It runs only when the workflow
# sets GATE_AWAIT_PUBLISH_RUN=1; unset, a missing chart or asset fails its
# reader.
AWAITED_PUBLISH_RUN=0
await_publish_run() {
	[[ "${GATE_AWAIT_PUBLISH_RUN:-0}" == 1 && "${AWAITED_PUBLISH_RUN}" == 0 ]] || return 0
	echo "Waiting for the whole publish run of ${GAG_IMAGE_TAG} (chart-publish)..."
	REPO="${REPO}" WAIT_TIMEOUT="${PUBLISH_RUN_TIMEOUT:-1200}" \
		bash "${SCRIPT_DIR}/wait-for-publish.sh" "${GAG_IMAGE_TAG}" || return 1
	AWAITED_PUBLISH_RUN=1
}

# crd_smoke — download the RC's signed v2 CRD manifest, verify its blob signature
# against the publish identity, apply it server-side, and assert all five v2 CRDs
# register — the helm-free install path operators actually use. Consumes the
# COSIGN_BIN that preflight_cosign resolved before anything billable ran. Each
# step returns explicitly, so the apply never follows a failed verify under a
# caller with errexit off (bash-style.md).
crd_smoke() {
	await_publish_run || return 1
	# Re-pin the cluster context (fail-closed) before the apply, independent of
	# which child last fetched credentials.
	gke_get_credentials_and_verify "${PROJECT}" "${ZONE}" "${CLUSTER}" || return 1

	echo "Downloading the signed v2 CRD manifest for ${GAG_IMAGE_TAG}..."
	gh_retry release download "${GAG_IMAGE_TAG}" --repo "${REPO}" \
		--pattern 'actions-gateway-crds-v2.yaml' \
		--pattern 'actions-gateway-crds-v2.yaml.cosign.bundle' \
		--dir "${WORKDIR}" --clobber || return 1

	local manifest="${WORKDIR}/actions-gateway-crds-v2.yaml"
	local bundle="${manifest}.cosign.bundle"

	echo "Verifying the manifest's blob signature against the publish identity..."
	"${COSIGN_BIN}" verify-blob --bundle "${bundle}" \
		--certificate-identity-regexp "$(release_identity_regexp)" \
		--certificate-oidc-issuer 'https://token.actions.githubusercontent.com' \
		"${manifest}" >/dev/null || return 1
	echo "  signature OK"

	echo "Applying the signed manifest (server-side) and asserting registration..."
	kubectl apply --server-side -f "${manifest}" || return 1
	local crd
	for crd in "${V2_CRDS[@]}"; do
		kubectl get crd "${crd}" >/dev/null || return 1
		echo "  ${crd} OK"
	done
}

# migrate_platform — print the `<os>-<arch>` suffix of the gag-migrate release
# asset that runs on this host, as build-migrate-binaries.sh names them.
migrate_platform() {
	local os arch
	os="$(uname -s | tr '[:upper:]' '[:lower:]')"
	case "$(uname -m)" in
	x86_64 | amd64) arch=amd64 ;;
	arm64 | aarch64) arch=arm64 ;;
	*)
		echo "no gag-migrate release binary for $(uname -m)" >&2
		return 1
		;;
	esac
	printf '%s-%s\n' "${os}" "${arch}"
}

# fetch_gag_migrate — download the RC's gag-migrate binary for this host, verify
# the signed SHA256SUMS against the publish identity and the binary against it,
# and print the binary's path. Nothing is executable until both checks pass, and
# every step returns explicitly so that holds under a caller with errexit off.
fetch_gag_migrate() {
	local platform name
	platform="$(migrate_platform)" || return 1
	name="gag-migrate-${GAG_IMAGE_TAG}-${platform}"
	gh_retry release download "${GAG_IMAGE_TAG}" --repo "${REPO}" \
		--pattern "${name}" \
		--pattern 'SHA256SUMS' \
		--pattern 'SHA256SUMS.cosign.bundle' \
		--dir "${WORKDIR}" --clobber >&2 || return 1

	"${COSIGN_BIN}" verify-blob --bundle "${WORKDIR}/SHA256SUMS.cosign.bundle" \
		--certificate-identity-regexp "$(release_identity_regexp)" \
		--certificate-oidc-issuer 'https://token.actions.githubusercontent.com' \
		"${WORKDIR}/SHA256SUMS" >/dev/null || return 1

	local want got
	want="$(awk -v f="${name}" '$2 == f { print $1 }' "${WORKDIR}/SHA256SUMS")"
	if command -v sha256sum >/dev/null 2>&1; then
		got="$(sha256sum "${WORKDIR}/${name}" | awk '{ print $1 }')"
	else
		got="$(shasum -a 256 "${WORKDIR}/${name}" | awk '{ print $1 }')"
	fi
	if [[ -z "${want}" || "${want}" != "${got}" ]]; then
		echo "${name}: checksum ${got} does not match SHA256SUMS (${want:-no entry})" >&2
		return 1
	fi
	chmod +x "${WORKDIR}/${name}"
	printf '%s\n' "${WORKDIR}/${name}"
}

# stored_versions_not_v2 — print `<crd> <storedVersions>` for each STORAGE_CRDS
# entry whose status.storedVersions is anything but exactly [v2], and nothing
# when all six are pruned. The reading upgrade.md's pre-upgrade check takes.
stored_versions_not_v2() {
	kubectl get crd "${STORAGE_CRDS[@]}" -o json |
		jq -r '.items[] | select(.status.storedVersions != ["v2"])
			| "\(.metadata.name) \(.status.storedVersions | tojson)"'
}

# storage_leg — the 1.10 storage advance on a cluster that has run 1.x:
# apply the main chart's PriorityClassAllowlist CRD, which `helm upgrade` never
# re-applies, run the RC's signed `gag-migrate storage-version`, and assert every
# actions-gateway.com CRD's storedVersions reads [v2].
#
# Mutates dogfood for good: once pruned, storedVersions stays [v2], so later runs
# take the sweep's "nothing to do" path and still assert the reading. The
# sweep's dry run checks its own preconditions and writes nothing.
storage_leg() {
	await_publish_run || return 1
	gke_get_credentials_and_verify "${PROJECT}" "${ZONE}" "${CLUSTER}"
	local context="gke_${PROJECT}_${ZONE}_${CLUSTER}"

	echo "Applying the main chart's PriorityClassAllowlist CRD for ${GAG_IMAGE_TAG}..."
	# Read the CRDs from a pulled chart: `helm show crds oci://…` prints its pull
	# banner on stdout (Helm 4.2.3), which breaks the captured manifest.
	helm pull "$(candidate_chart)" \
		--version "${GAG_IMAGE_TAG#v}" --untar --untardir "${WORKDIR}/chart" >/dev/null || return 1
	helm show crds "${WORKDIR}/chart/actions-gateway" >"${WORKDIR}/actions-gateway-crds.yaml" || return 1
	kubectl apply -f "${WORKDIR}/actions-gateway-crds.yaml" || return 1

	echo "Downloading and verifying the signed gag-migrate binary for ${GAG_IMAGE_TAG}..."
	local gag_migrate
	gag_migrate="$(fetch_gag_migrate)" || return 1
	echo "  signature and checksum OK"

	echo "Previewing the storage sweep (writes nothing)..."
	"${gag_migrate}" storage-version --context "${context}" || return 1
	echo "Running the storage sweep..."
	"${gag_migrate}" storage-version --context "${context}" --apply --assume-yes || return 1

	echo "Asserting every actions-gateway.com CRD stores only v2..."
	local unpruned
	unpruned="$(stored_versions_not_v2)" || return 1
	if [[ -n "${unpruned}" ]]; then
		echo "storedVersions is not [\"v2\"] after the sweep:" >&2
		printf '  %s\n' "${unpruned}" >&2
		return 1
	fi
	local crd
	for crd in "${STORAGE_CRDS[@]}"; do
		echo "  ${crd} storedVersions [\"v2\"]"
	done
}

# preflight_probe — set PROBE_BIN when the rename leg will run. Like
# preflight_cosign, called before any billable work.
preflight_probe() {
	leg_selected rename || return 0
	local probe="${PROBE:-${REPO_ROOT}/.build/probe}"
	[[ -x "${probe}" ]] || {
		echo "the scale-set probe was not found at ${probe} — build it with: make build-probe" >&2
		echo "  (the rename leg reads GitHub's scale sets with it)" >&2
		return 1
	}
	PROBE_BIN="${probe}"
}

# apply_rename_set LABEL — create the leg's RunnerSet, or rename it to LABEL.
apply_rename_set() {
	kubectl apply -f - <<-EOF
		apiVersion: actions-gateway.com/v2
		kind: RunnerSet
		metadata:
		  name: ${RENAME_SET}
		  namespace: ${TENANT_NAMESPACE}
		spec:
		  gatewayRef:
		    name: dogfood
		  templateRef:
		    name: default
		  runnerLabels: ["$1"]
		  maxWorkers: 1
	EOF
}

# restore_rename_set — give the set its first name back.
restore_rename_set() {
	[[ -n "${RENAME_RESTORE}" ]] || return 0
	echo "Renaming RunnerSet ${RENAME_SET} back to ${RENAME_LABEL}..."
	apply_rename_set "${RENAME_LABEL}" || return 1
	RENAME_RESTORE=""
}

rename_set_json() {
	kubectl get runnerset "${RENAME_SET}" -n "${TENANT_NAMESPACE}" -o json
}

# The rename_wait conditions. Each prints something once it holds, and nothing
# before.

# rename_live_id LABEL — the id at GitHub of the scale set the AGC serves as LABEL.
rename_live_id() {
	rename_set_json | jq -r --arg name "$1" '.status.scaleSets[]?
		| select(.name == $name and .retiringSince == null and (.id // 0) > 0) | .id'
}

# rename_retiring ID — the condition and the record both say ID is draining.
rename_retiring() {
	rename_set_json | jq -r --argjson id "$1" 'select(
		any(.status.scaleSets[]?; .id == $id and .retiringSince != null) and
		any(.status.conditions[]?; .type == "ScaleSetRetiring" and .status == "True")
	) | "retiring"'
}

# rename_settled — no scale set the set gave up is left. Read it after
# rename_live_id: the AGC records the new name and the old one's retirement in
# one write, so before that a rename it has not seen also reads as settled.
rename_settled() {
	rename_set_json | jq -r 'select(all(.status.scaleSets[]?; .retiringSince == null)) | "settled"'
}

# rename_events — the set's retirement Events, one `reason: message` a line.
rename_events() {
	kubectl get events -n "${TENANT_NAMESPACE}" \
		--field-selector "involvedObject.kind=RunnerSet,involvedObject.name=${RENAME_SET}" \
		-o 'jsonpath={range .items[*]}{.reason}{": "}{.message}{"\n"}{end}'
}

# rename_retired_event ID — the ScaleSetRetired Event for ID. Matched on the id
# because an earlier run's Event for the same name is kept for an hour.
rename_retired_event() {
	rename_events | awk -v id="(id $1)" '/^ScaleSetRetired: / && index($0, id) { print; exit }'
}

# probe_list URL — run the probe's listing of URL's scale sets, deleting nothing.
# The App key goes from the Secret to the probe through a pipe, never a file or
# a variable.
probe_list() {
	GITHUB_APP_PRIVATE_KEY=<(kubectl get secret github-app-v1 -n "${TENANT_NAMESPACE}" \
		-o jsonpath='{.data.privateKey}' | base64 -d) \
		GITHUB_APP_ID="${APP_ID}" GITHUB_APP_INSTALLATION_ID="${INSTALLATION_ID}" \
		GITHUB_ORG_URL="$1" PROBE_SCALESET_TEST=true PROBE_SCALESET_CLEANUP=true \
		PROBE_SCALESET_DRY_RUN=true PROBE_SCALESET_PRUNE_PREFIX="" PROBE_SCALESET_NAME="" \
		"${PROBE_BIN}"
}

# github_scale_sets — print `<id> <name>` for each scale set registered where the
# standing gateway registers its own.
github_scale_sets() {
	local url log="${WORKDIR}/rename-probe.log"
	url="$(kubectl get actionsgateway dogfood -n "${TENANT_NAMESPACE}" -o jsonpath='{.spec.githubURL}')" || return 1
	run_bounded "${GH_ATTEMPT_TIMEOUT}" probe_list "${url}" >"${log}" 2>&1 || {
		echo "  the scale-set listing failed: $(tail -n 1 "${log}")" >&2
		return 1
	}
	awk '/registered scale set"/ {
		id = name = ""
		for (i = 1; i <= NF; i++) {
			if ($i ~ /^id=/) id = substr($i, 4)
			if ($i ~ /^name=/) name = substr($i, 6)
		}
		print id, name
	}' "${log}"
}

# github_serves ID NAME [GONE] — GitHub lists scale set ID as NAME, and none
# named GONE. Requiring NAME is what keeps an empty or unreadable listing, or
# one of the wrong scope, from reading as a deletion. A cut-off one still could:
# the listing is newest first, and whether GitHub limits it is unmeasured.
github_serves() {
	local list
	list="$(github_scale_sets)" || return 1
	awk -v want="$1 $2" -v gone="${3:-}" '
		$0 == want { found = 1 }
		gone != "" && $2 == gone { left = 1 }
		END { if (found && !left) print "yes" }' <<<"${list}"
}

# rename_wait WHAT CONDITION... — poll CONDITION until it prints something, and
# print that. A failed read counts as not yet. Fails after RENAME_TIMEOUT.
rename_wait() {
	local what="$1" started="${SECONDS}" got
	shift
	while true; do
		got="$("$@")" || got=""
		if [[ -n "${got}" ]]; then
			printf '%s\n' "${got}"
			return 0
		fi
		((SECONDS - started < RENAME_TIMEOUT)) || break
		sleep "${RENAME_POLL_INTERVAL}"
	done
	{
		echo "error: not seen within ${RENAME_TIMEOUT}s: ${what}."
		echo "  What RunnerSet ${RENAME_SET} reports:"
		rename_set_json | jq -r '.status | "    scaleSets: \(.scaleSets // [] | tojson)",
			(.conditions[]? | "    \(.type)=\(.status) \(.reason): \(.message)")' || true
		rename_events | awk '{ print "    Event " $0 }' || true
	} >&2
	return 1
}

# rename_leg — rename an idle RunnerSet, require the AGC to retire the scale set
# it gave up and GitHub to stop listing it, then rename the set back and require
# the same of the second name. What it proves, and what it leaves unproven:
# docs/operations/release.md § "The legs the gate runs", step 8.
#
# Each step returns explicitly, so a later one never follows a failed wait under
# a caller with errexit off.
rename_leg() {
	gke_get_credentials_and_verify "${PROJECT}" "${ZONE}" "${CLUSTER}" || return 1

	local old_id new_id back_id event
	echo "Registering RunnerSet ${RENAME_SET} as ${RENAME_LABEL}..."
	apply_rename_set "${RENAME_LABEL}" || return 1
	old_id="$(rename_wait "a scale set registered as ${RENAME_LABEL}" rename_live_id "${RENAME_LABEL}")" || return 1
	rename_wait "an earlier run's retirement ending" rename_settled >/dev/null || return 1
	rename_wait "GitHub listing ${RENAME_LABEL} (id ${old_id})" \
		github_serves "${old_id}" "${RENAME_LABEL}" >/dev/null || return 1
	echo "  GitHub lists ${RENAME_LABEL} (id ${old_id})"

	echo "Renaming it to ${RENAME_LABEL_NEXT}..."
	RENAME_RESTORE=1
	apply_rename_set "${RENAME_LABEL_NEXT}" || return 1
	rename_wait "ScaleSetRetiring=True for ${RENAME_LABEL} (id ${old_id})" \
		rename_retiring "${old_id}" >/dev/null || return 1
	echo "  ScaleSetRetiring=True"
	new_id="$(rename_wait "a scale set registered as ${RENAME_LABEL_NEXT}" rename_live_id "${RENAME_LABEL_NEXT}")" || return 1
	event="$(rename_wait "a ScaleSetRetired Event for ${RENAME_LABEL} (id ${old_id})" \
		rename_retired_event "${old_id}")" || return 1
	echo "  ${event}"
	rename_wait "GitHub listing ${RENAME_LABEL_NEXT} (id ${new_id}) and no ${RENAME_LABEL}" \
		github_serves "${new_id}" "${RENAME_LABEL_NEXT}" "${RENAME_LABEL}" >/dev/null || return 1
	echo "  GitHub lists ${RENAME_LABEL_NEXT} (id ${new_id}) and no longer lists ${RENAME_LABEL}"

	restore_rename_set || return 1
	back_id="$(rename_wait "a scale set registered as ${RENAME_LABEL} again" rename_live_id "${RENAME_LABEL}")" || return 1
	rename_wait "the retirement of ${RENAME_LABEL_NEXT} (id ${new_id}) ending" rename_settled >/dev/null || return 1
	rename_wait "GitHub listing ${RENAME_LABEL} (id ${back_id}) and no ${RENAME_LABEL_NEXT}" \
		github_serves "${back_id}" "${RENAME_LABEL}" "${RENAME_LABEL_NEXT}" >/dev/null || return 1
	echo "  GitHub lists ${RENAME_LABEL} (id ${back_id}) and no longer lists ${RENAME_LABEL_NEXT}"
}

# dump_diagnostics — snapshot the cluster's scheduling state to stdout before
# teardown destroys it. Scaling the pool to 0 cordons the nodes and evicts
# every pod, which erases the FailedScheduling (or crash-loop) evidence that
# explains a failed gate — so without it diagnosing a failure needs a
# second billable run just to watch it happen again. Runs only on failure,
# from a subshell in teardown(): the context pin re-runs fail-closed here (the
# failure may predate any credential fetch, and its `exit` on a wrong context
# only kills the subshell), and every step is best-effort so a broken or
# unreachable cluster can never block the teardown that follows.
dump_diagnostics() {
	echo "=== Failure diagnostics (cluster snapshot before teardown evicts it) ==="
	gke_get_credentials_and_verify "${PROJECT}" "${ZONE}" "${CLUSTER}" || {
		echo "could not pin the cluster context — skipping the snapshot" >&2
		return 0
	}
	echo "--- Nodes ---"
	kubectl get nodes -o wide || true
	echo "--- Pods (all namespaces) ---"
	kubectl get pods -A -o wide || true
	echo "--- Unhealthy pod detail (scheduling/image/crash reasons) ---"
	local ns name _rest
	kubectl get pods -A --no-headers \
		--field-selector 'status.phase!=Running,status.phase!=Succeeded' 2>/dev/null |
		while read -r ns name _rest; do
			kubectl describe pod -n "${ns}" "${name}" || true
		done || true
	echo "--- Events (all namespaces, oldest first) ---"
	kubectl get events -A --sort-by=.lastTimestamp || true
	echo "=== End failure diagnostics ==="
}

# Where teardown writes once its own output is gone. A closed terminal fails
# every write, so errexit ended the trap at its first echo, and the stop
# scripts, which print before they act, died at theirs.
TEARDOWN_LOG="${TEARDOWN_LOG:-${REPO_ROOT}/tmp/validate-release-teardown.log}"

# teardown_output GATE_RC — print the blank line teardown opens with, on stdout
# and on stderr, and move both to TEARDOWN_LOG if either write fails. Each probe
# runs in a subshell, so a SIGPIPE ends the probe rather than the trap.
teardown_output() {
	if (echo "") 2>/dev/null && (echo "" >&2); then
		return 0
	fi
	mkdir -p "$(dirname "${TEARDOWN_LOG}")"
	exec >>"${TEARDOWN_LOG}" 2>&1 || exec >/dev/null 2>&1
	echo "=== $(date -u +%Y-%m-%dT%H:%M:%SZ): the gate's output is gone (exit $1); teardown continues here ==="
}

# arm_teardown — run teardown on every ending bash can trap. EXIT alone is not
# enough: after an untrapped INT, TERM or HUP bash runs it with the last
# command's status, 0, so the gate would record no failure and dump
# nothing. A signal ignored when the gate started, as `nohup` ignores HUP, stays
# ignored: bash cannot trap it.
arm_teardown() {
	trap teardown EXIT
	trap 'exit 130' INT
	trap 'exit 143' TERM
	trap 'exit 129' HUP
}

# teardown — EXIT trap: route e2e + CI off GAG and scale the cluster back to 0 on
# both success and failure, so a failed gate never strands billable nodes. Each
# step is guarded so one failure does not skip the rest. On failure, diagnostics
# are captured FIRST — the scale-down below destroys the evidence.
#
# stop.sh fails rather than stranding in-flight workers, so the guard below can
# leave the system pool up, which is the cheaper failure. The lease stays held
# in that case, so --reclaim retries the stop scripts once the drain can
# finish.
teardown() {
	local rc="$?"
	# A hangup leaves nobody to want the cluster up, and a second one arrives
	# from the shell that closed with the terminal. The stop scripts inherit it.
	trap '' HUP
	teardown_output "${rc}"
	# A gate whose lease another holder took has a successor on this cluster.
	# Every step below would tear down or reset the successor's run, so none
	# runs. The trap is armed only once the lease is taken, so no lease means
	# something deleted it, most likely a reclaimer whose own gate may be about
	# to start: re-take it, so the teardown runs on the record or not at all. A
	# create that fails skips only if another holder is now recorded; an
	# unreadable lease still leaves this run's nodes as the likeliest thing up.
	local ownership
	ownership="$(lease_ownership "${PROJECT}" "${ZONE}" "${CLUSTER}")"
	if [[ "${ownership}" == none ]] &&
		! lease_acquire "${PROJECT}" "${ZONE}" "${CLUSTER}" "${GAG_IMAGE_TAG:-}"; then
		ownership="$(lease_ownership "${PROJECT}" "${ZONE}" "${CLUSTER}")"
	fi
	if [[ "${ownership}" == lost ]]; then
		lease_renew_stop
		[[ -n "${WORKDIR}" ]] && rm -rf "${WORKDIR}"
		progress_event gate fail "lease taken by another holder"
		echo "=== Teardown SKIPPED: another holder took this gate's lease ===" >&2
		echo "  $(lease_describe "${PROJECT}" "${ZONE}" "${CLUSTER}")" >&2
		echo "  This run's renewals lapsed and the cluster now belongs to that holder;" >&2
		echo "  tearing it down would end their run. This gate's verdict does not stand." >&2
		exit 1
	fi
	# Keep the lease fresh through a drain that can outlast its duration, but
	# never TERM this trap: see lease_renew_start.
	lease_renew_stop
	lease_renew_start "${PROJECT}" "${ZONE}" "${CLUSTER}"
	if ((rc != 0)); then
		# Record the terminal state before the diagnostics dump: a renderer
		# watching the stream should learn the gate died now, not after a
		# minute of cluster snapshotting.
		progress_event gate fail "gate exited ${rc}"
		(dump_diagnostics) || echo "diagnostics dump failed — continuing teardown" >&2
	fi
	progress_phase teardown "Scaling dogfood back to 0 nodes at rest"
	echo "=== Teardown (self-cleaning; runs on success and failure) ==="
	# Before the stop scripts, and unconditionally: a gate that died mid-leg left
	# the tenant's pods ceiling tightened, and nothing else here puts it back.
	restore_e2e_quota || echo "restoring the e2e quota failed — continuing teardown" >&2
	cancel_unfinished_runs
	# The AGC goes down before this name's own retirement ends; the next one up
	# finishes it.
	restore_rename_set || echo "renaming ${RENAME_SET} back failed; the next rename leg does it — continuing teardown" >&2
	local stopped=1
	bash "${SCRIPT_DIR}/e2e-stop.sh" || {
		stopped=0
		echo "e2e-stop failed — continuing teardown" >&2
	}
	bash "${SCRIPT_DIR}/stop.sh" || {
		stopped=0
		echo "stop failed — continuing teardown" >&2
	}
	restore_cpu_budget || echo "restoring the workers ceiling failed — continuing teardown" >&2
	[[ -n "${WORKDIR}" ]] && rm -rf "${WORKDIR}"
	# Release LAST, and only once both stop scripts succeeded: the lease is the
	# claim that this run still owns billable state, and --reclaim keys on it
	# alone. A teardown killed mid-drain and one whose stop scripts refused and
	# returned both leave nodes up, so both must leave the lease for a reclaim.
	# Renewal ends here either way: a kept lease must lapse so another host can
	# reclaim it, and a released one has nothing left to renew.
	lease_renew_stop
	if ((!stopped)); then
		progress_event teardown "done" "incomplete; lease kept for --reclaim"
		echo "=== Teardown INCOMPLETE (exit ${rc}): a stop script refused, so nodes may still bill ===" >&2
		echo "  The lease is kept, so the next gate or" >&2
		echo "  PROJECT=${PROJECT} CLUSTER=${CLUSTER} ZONE=${ZONE} REPO=${REPO} scripts/dogfood/validate-release.sh --reclaim" >&2
		echo "  retries the teardown once the drain the stop scripts reported can converge." >&2
		# A trap that returns keeps the script's status, so a pass would exit 0
		# with nodes still billing. The verdict stands (`teardown done`, not
		# `fail`, keeps the stream reading `passed`); only the status changes.
		if ((rc == 0)); then
			echo "  The gate PASSED; it exits 1 because the cluster is not at rest." >&2
			exit 1
		fi
		return 0
	fi
	lease_release "${PROJECT}" "${ZONE}" "${CLUSTER}"
	progress_event teardown "done"
	echo "=== Teardown complete (exit ${rc}) ==="
}

# progress_reset_unless_held — empty the previous run's phase stream, so that
# nothing can read its terminal event as this run's during the minutes a
# preflight takes (docs/operations/release.md § "Where is it right now?").
#
# Held is the state that must not be cleared: a live gate may own that stream,
# and lease_acquire refuses this run moments later anyway. Unknown is treated
# the same, since an unreadable lease cannot rule a live owner out. Every other
# state (free, orphaned, foreign) means no live owner, so the stream is spent.
progress_reset_unless_held() {
	case "$(lease_state "${PROJECT}" "${ZONE}" "${CLUSTER}")" in
	held | unknown) return 0 ;;
	esac
	progress_init
}

# reclaim_orphaned_gate [CONFIRM] — tear down what a killed gate left running,
# before this run spends anything. CONFIRM=1 asks first (the --reclaim entry;
# the gate proper has already confirmed the same target).
#
# The lease is the only trigger: `free` returns having touched nothing, a
# `foreign` or `unknown` record is reported rather than acted on, and a live
# lease is refused. An orphaned lease is taken over before anything is torn
# down and renewed while the stop scripts drain, so a second reclaimer cannot
# run alongside. Why: docs/operations/release.md § "A killed gate is reclaimed
# by the next one".
reclaim_orphaned_gate() {
	local confirm="${1:-0}" state
	state="$(lease_state "${PROJECT}" "${ZONE}" "${CLUSTER}")"
	case "${state}" in
	free)
		return 0
		;;
	held)
		echo "error: another release gate already owns ${PROJECT}/${ZONE}/${CLUSTER}." >&2
		echo "  $(lease_describe "${PROJECT}" "${ZONE}" "${CLUSTER}")" >&2
		echo "  Two gates on one cluster resize the pool under each other and tear down" >&2
		echo "  each other's tenants. Wait for it to finish, or stop it, then re-run." >&2
		return 1
		;;
	foreign)
		echo "error: ${PROJECT}/${ZONE}/${CLUSTER} has a lease this gate cannot judge." >&2
		echo "  $(lease_describe "${PROJECT}" "${ZONE}" "${CLUSTER}")" >&2
		echo "  It names no host/pid holder or no readable renewal, so it is never" >&2
		echo "  reclaimed automatically. Confirm no gate is running, then delete it." >&2
		return 1
		;;
	unknown)
		echo "error: could not read the release-gate lease on ${PROJECT}/${ZONE}/${CLUSTER}." >&2
		echo "  $(lease_describe "${PROJECT}" "${ZONE}" "${CLUSTER}")" >&2
		echo "  An unreadable lease is not a free one: another gate may hold it." >&2
		echo "  Check gcloud credentials and that the cluster exists, then re-run." >&2
		return 1
		;;
	esac

	echo "An earlier release gate against this target did not finish tearing down:"
	echo "  $(lease_describe "${PROJECT}" "${ZONE}" "${CLUSTER}")"
	echo "  Its owner is gone; the nodes it scaled up are not. Reclaiming them first."
	if ((confirm)); then
		confirm_or_exit "$(printf 'Tear down the cluster that orphaned gate left running?\n  Project: %s\n  Cluster: %s  (zone %s)\nThis routes e2e + CI off GAG and scales the cluster back to 0 nodes.' \
			"${PROJECT}" "${CLUSTER}" "${ZONE}")"
	fi

	if ! lease_takeover "${PROJECT}" "${ZONE}" "${CLUSTER}"; then
		echo "error: another holder claimed ${PROJECT}/${ZONE}/${CLUSTER} first." >&2
		echo "  $(lease_describe "${PROJECT}" "${ZONE}" "${CLUSTER}")" >&2
		return 1
	fi
	lease_renew_start "${PROJECT}" "${ZONE}" "${CLUSTER}"

	# The stop scripts pin the cluster context fail-closed themselves and drain
	# before they delete, so a reclaim cannot scale down under live work.
	export ASSUME_YES=1
	local failed=0
	bash "${SCRIPT_DIR}/e2e-stop.sh" || failed=1
	bash "${SCRIPT_DIR}/stop.sh" || failed=1
	lease_renew_stop
	if ((failed)); then
		echo "error: the orphaned run's teardown did not complete." >&2
		echo "  The lease is kept so the next run retries it — the usual cause is a drain" >&2
		echo "  that will not converge, which means live work the stop scripts refuse to" >&2
		echo "  strand. Read their output above; re-run with --reclaim once it clears." >&2
		return 1
	fi
	lease_release "${PROJECT}" "${ZONE}" "${CLUSTER}"
	echo "  Reclaim complete — the orphaned run's cluster is back at rest."
}

# local_run_notice — before a local run spends, say that it records nothing
# publish reads, and name the tag's CI gate run when one is waiting for its
# approval. Saying it only at the end left two 1.10 candidates validated locally
# while rc.1's CI run waited eight hours.
local_run_notice() {
	[[ -z "${GATE_EVIDENCE_FILE:-}" ]] || return 0
	echo "This is a local run, and it records nothing publish reads: a stable tag needs"
	echo "  the legs passed by validate-candidate.yml in CI. Run locally to diagnose."
	local waiting
	waiting="$(gh run list --repo "${REPO}" --workflow validate-candidate.yml \
		--status waiting --limit 20 --json databaseId,displayTitle \
		--jq "[.[] | select(.displayTitle | endswith(\" ${GAG_IMAGE_TAG}\")) | .databaseId] | first // empty" \
		2>/dev/null)" || waiting=""
	if [[ -n "${waiting}" ]]; then
		echo "  The CI gate run for ${GAG_IMAGE_TAG} is waiting for approval in dogfood-validation:"
		echo "  https://github.com/${REPO}/actions/runs/${waiting}"
	fi
}

# confirm_target — show the resolved target and require one confirmation before
# any billable/cluster write. Honors ASSUME_YES for the operator (set BEFORE the
# child ASSUME_YES=1 export, so the human still gates the wrapper itself).
confirm_target() {
	confirm_or_exit "$(printf 'About to run the full pre-GA dogfood validation gate:\n  RC tag:  %s\n  Project: %s\n  Cluster: %s  (zone %s)\n  Repo:    %s\nThis scales up billable GKE nodes, deploys the RC, re-runs the e2e matrix on GAG,\nsmoke-tests the signed CRD artifact,\nruns the storage-version sweep (it rewrites stored objects for good), then tears the environment back down to 0 nodes.' \
		"${GAG_IMAGE_TAG}" "${PROJECT}" "${CLUSTER}" "${ZONE}" "${REPO}")"
}

# tag_legs TAG — print the comma-separated legs TAG's own gate-legs.sh lists.
# Parsed rather than sourced: the gate holds cloud credentials, so it runs no
# code from the tag.
tag_legs() {
	local tag="$1" file="scripts/dogfood/lib/gate-legs.sh" text legs
	if ! git -C "${REPO_ROOT}" rev-parse --verify --quiet "${tag}^{commit}" >/dev/null; then
		echo "error: no tag ${tag} in this checkout, so its legs are unknown: git fetch origin tag ${tag}, or name them with --legs" >&2
		return 1
	fi
	text="$(git -C "${REPO_ROOT}" show "${tag}:${file}" 2>/dev/null)" || text=""
	legs="$(awk '/^GATE_LEGS_ALL=\([a-z0-9 -]+\)$/ {
		sub(/^GATE_LEGS_ALL=\(/, ""); sub(/\)$/, ""); gsub(/ +/, ","); print
	}' <<<"${text}")"
	if [[ -z "${legs}" ]]; then
		echo "error: ${tag} lists no legs in ${file}; name the ones to run with --legs" >&2
		return 1
	fi
	printf '%s\n' "${legs}"
}

# select_legs LIST TAG — set GATE_LEGS from a comma-separated LIST of leg names,
# in GATE_LEGS_ALL's order whatever order LIST names them in. `all` selects every
# leg, and an empty LIST the ones TAG lists. Exit 2 on a name the gate does not
# run or a TAG with no readable list, before anything spends.
select_legs() {
	local list="$1" tag="${2:-}" leg known
	GATE_LEGS=()
	if [[ "${list}" == all ]]; then
		GATE_LEGS=("${GATE_LEGS_ALL[@]}")
		return 0
	fi
	if [[ -z "${list}" ]]; then
		list="$(tag_legs "${tag}")" || return 2
	fi
	local -a requested=()
	local -A want=()
	IFS=',' read -r -a requested <<<"${list}"
	for leg in "${requested[@]}"; do
		leg="${leg// /}"
		[[ -n "${leg}" ]] || continue
		known=0
		for k in "${GATE_LEGS_ALL[@]}"; do
			if [[ "${k}" == "${leg}" ]]; then
				known=1
			fi
		done
		if ((!known)); then
			echo "error: unknown leg '${leg}' (the gate runs: ${GATE_LEGS_ALL[*]})" >&2
			return 2
		fi
		want["${leg}"]=1
	done
	for leg in "${GATE_LEGS_ALL[@]}"; do
		if [[ -n "${want[${leg}]:-}" ]]; then
			GATE_LEGS+=("${leg}")
		fi
	done
	if ((${#GATE_LEGS[@]} == 0)); then
		echo "error: --legs named no leg" >&2
		return 2
	fi
}

# leg_selected LEG — whether this run executes LEG.
leg_selected() {
	local leg
	for leg in "${GATE_LEGS[@]}"; do
		[[ "${leg}" == "$1" ]] && return 0
	done
	return 1
}

# evidence_start — begin GATE_EVIDENCE_FILE with the candidate tag and the
# commit it names on the remote, before anything billable. Nothing when the file
# is unset or the tag is not a candidate. The commit is the remote's because the
# gate runs main's scripts, not the candidate's tree, and publish compares it
# with the candidate tag's commit in its own checkout.
evidence_start() {
	[[ -n "${GATE_EVIDENCE_FILE:-}" && "${GAG_IMAGE_TAG}" == v*-* ]] || return 0
	local commit
	if ! commit="$(gh_retry api "repos/${REPO}/commits/${GAG_IMAGE_TAG}" --jq '.sha')" ||
		[[ ! "${commit}" =~ ^[0-9a-f]{40}$ ]]; then
		echo "error: could not resolve ${GAG_IMAGE_TAG}'s commit on ${REPO} for the gate's evidence." >&2
		return 1
	fi
	printf 'tag %s\ncommit %s\n' "${GAG_IMAGE_TAG}" "${commit}" >"${GATE_EVIDENCE_FILE}"
}

# evidence_leg LEG — add LEG's pass to GATE_EVIDENCE_FILE, when evidence_start
# began one.
evidence_leg() {
	[[ -n "${GATE_EVIDENCE_FILE:-}" && -s "${GATE_EVIDENCE_FILE}" ]] || return 0
	printf 'leg %s\n' "$1" >>"${GATE_EVIDENCE_FILE}"
}

main() {
	if [[ "${1:-}" == "-h" || "${1:-}" == "--help" ]]; then
		usage
		exit 0
	fi
	local reclaim_only=0 rc_tag="" legs_arg=""
	if [[ "${1:-}" == "--legs" ]]; then
		if [[ $# -lt 2 ]]; then
			usage
			exit 2
		fi
		legs_arg="$2"
		shift 2
	fi
	if [[ "${1:-}" == "--reclaim" ]]; then
		reclaim_only=1
	else
		rc_tag="${1:-}"
		if [[ -z "${rc_tag}" ]]; then
			echo "error: <rc-tag> is required" >&2
			usage
			exit 2
		fi
	fi

	if ((!reclaim_only)); then
		select_legs "${legs_arg}" "${rc_tag}" || exit 2
	fi

	: "${PROJECT:?PROJECT must be set}"
	: "${CLUSTER:?CLUSTER must be set}"
	: "${ZONE:?ZONE must be set}"
	: "${REPO:?REPO must be set}"

	require_cmd gcloud "https://cloud.google.com/sdk/docs/install"
	require_cmd kubectl "https://kubernetes.io/docs/tasks/tools/"
	require_cmd gke-gcloud-auth-plugin \
		"https://cloud.google.com/kubernetes-engine/docs/how-to/cluster-access-for-kubectl#install_plugin"
	require_cmd gh "https://cli.github.com/"

	# --reclaim stops here: it only ever tears down, so it needs neither the
	# deploy toolchain nor an RC tag, and reporting a clean target must stay
	# free enough that a session can run it on any suspicion.
	if ((reclaim_only)); then
		if [[ "$(lease_state "${PROJECT}" "${ZONE}" "${CLUSTER}")" == "free" ]]; then
			echo "No release gate holds ${PROJECT}/${ZONE}/${CLUSTER} — nothing to reclaim."
			echo "  (A cluster left up by something other than this gate is not visible here:"
			echo "  no lease, no reclaim. Check it by hand and use scripts/dogfood/stop.sh.)"
			exit 0
		fi
		reclaim_orphaned_gate 1
		exit 0
	fi

	require_cmd helm "https://helm.sh/docs/intro/install/"
	# Not require_cmd: cosign is a repo-local pinned download, not a PATH tool.
	preflight_cosign
	preflight_probe

	# The positional RC tag is the GAG image/CRD ref for the child scripts.
	GAG_IMAGE_TAG="${rc_tag}"
	APP_ID="${APP_ID:-${APP_ID_DEFAULT}}"
	if [[ -z "${INSTALLATION_ID:-}" ]]; then
		echo "Resolving INSTALLATION_ID for App ${APP_ID} on ${REPO%%/*}..."
		INSTALLATION_ID="$(resolve_installation_id)"
		[[ -n "${INSTALLATION_ID}" ]] || {
			echo "could not resolve an installation for App ${APP_ID} on ${REPO%%/*}" >&2
			exit 1
		}
	fi

	# Before anything spends: evidence a run cannot attribute to a commit is
	# evidence publish cannot use.
	evidence_start || exit 1

	local_run_notice
	confirm_target

	# Before preflight, not after it: until the stream is emptied, every reader
	# meets the previous run's terminal event and reports it as this run's.
	progress_reset_unless_held

	# Reclaim before anything else spends: a gate killed mid-run left this
	# cluster scaled up, and a run that deployed on top of it would inherit the
	# leak instead of ending it. Also the point where a second concurrent gate
	# is refused, cheaply.
	reclaim_orphaned_gate

	# After the reclaim, because that is what releases an orphaned run's nodes
	# and so decides how much of the CPU budget is already spoken for.
	quota_preflight

	# Claim the target, then arm the teardown that releases it. The lease is
	# taken here rather than at reclaim time so it spans exactly the window in
	# which this run owns billable state. Two gates that raced through the
	# check above both arrive here; the Lease create decides, and the loser has
	# spent nothing.
	if ! lease_acquire "${PROJECT}" "${ZONE}" "${CLUSTER}" "${GAG_IMAGE_TAG}"; then
		echo "error: another release gate claimed ${PROJECT}/${ZONE}/${CLUSTER} during this one's preflight." >&2
		echo "  $(lease_describe "${PROJECT}" "${ZONE}" "${CLUSTER}")" >&2
		exit 1
	fi

	# Everything below mutates the cluster — arm the self-cleaning teardown first.
	arm_teardown
	# Renew for as long as this process lives, so a host that cannot check this
	# pid reads the lease as held, and stop the gate if another holder takes it.
	# Teardown replaces it with a renewer that does not signal.
	lease_renew_start "${PROJECT}" "${ZONE}" "${CLUSTER}" stop-owner

	# The stream was emptied before preflight; this is the first event in it, so
	# a run that aborted earlier leaves an empty stream rather than a half one,
	# and an empty stream renders `preflight` rather than an in-flight gate.
	#
	# The gate-start detail is the RC tag by contract — it is what the status
	# renderer reports as .rc (lib/progress.sh).
	progress_event gate start "${GAG_IMAGE_TAG}"
	if [[ -n "${RELEASE_STATUS_FILE}" ]]; then
		echo ""
		echo "Progress: ${RELEASE_STATUS_FILE} holds where this gate is, one JSON object,"
		echo "  refreshed on every phase transition and e2e heartbeat. Watch it from an"
		echo "  agent session with:"
		echo "    ${REPO_ROOT}/scripts/agent/record-launch.sh bash ${SCRIPT_DIR}/release-sentinel.sh"
	fi

	# Child scripts run unattended past this point. DOGFOOD_RUNNER_IMAGE is
	# intentionally left as-is (unset => setup.sh preserves the live image).
	export GAG_IMAGE_TAG APP_ID INSTALLATION_ID
	export ASSUME_YES=1

	WORKDIR="$(mktemp -d "${REPO_ROOT}/tmp/validate-release.XXXXXX")"

	progress_phase deploy "Deploying the RC and routing CI to GAG"
	deploy_leg
	progress_event deploy "done"

	echo "Legs this run: ${GATE_LEGS[*]}"

	if leg_selected kata; then
		progress_phase e2e "Running the e2e matrix on GAG runners"
		e2e_leg
		progress_event e2e "done"

		progress_phase kata-plain "Running a job on the kata-plain template"
		kata_plain_leg
		progress_event kata-plain "done"

		progress_phase container-job "Running a job in a container on the kata-dind template"
		container_job_leg kata-dind
		progress_event container-job "done"

		progress_phase sizing "Asserting the derived worker sizing profiles"
		sizing_leg
		progress_event sizing "done"

		progress_phase capacity "Driving the admission ladder's quota rung"
		capacity_leg
		progress_event capacity "done" "${CAPACITY_DRIVEN}"
		evidence_leg kata
	fi

	if leg_selected crd-smoke; then
		progress_phase crd-smoke "Verifying the signed v2 CRD artifact"
		crd_smoke
		progress_event crd-smoke "done"
		evidence_leg crd-smoke
	fi

	# Readings, not gates: soak_leg returns 0 whatever it finds, because a
	# negative reading is evidence the release exists to gather rather than a
	# reason to reject the candidate. See its own comment for why it sits here.
	if leg_selected soak; then
		progress_phase soak "Taking the v2 soak reading (Q1059)"
		soak_leg
		progress_event soak "done"
		evidence_leg soak
	fi

	if leg_selected storage; then
		progress_phase storage "Running the storage-version sweep and reading storedVersions (Q1171)"
		storage_leg
		progress_event storage "done"
		evidence_leg storage
	fi

	if leg_selected rename; then
		progress_phase rename "Renaming a runner set and reading the retired scale set at GitHub"
		rename_leg
		progress_event rename "done"
		evidence_leg rename
	fi

	if leg_selected dind; then
		progress_phase dind "Running the e2e matrix on the privileged-dind template (Q1159)"
		dind_leg
		progress_event dind "done"

		progress_phase container-job "Running a job in a container on the privileged-dind template"
		container_job_leg privileged-dind
		progress_event container-job "done"
		evidence_leg dind
	fi

	if leg_selected dragonfly; then
		progress_phase dragonfly "Running the e2e matrix on Kata with the Dragonfly mirror back end (Q1160)"
		dragonfly_leg
		progress_event dragonfly "done"
		evidence_leg dragonfly
	fi

	if leg_selected rootless-buildkit; then
		progress_phase rootless-buildkit "Building an image on the rootless-buildkit template"
		rootless_leg rootless-buildkit rootless-build.yml
		progress_event rootless-buildkit "done"
		evidence_leg rootless-buildkit
	fi

	if leg_selected rootless-dind; then
		progress_phase rootless-dind "Running container jobs on the rootless-dind template"
		rootless_leg rootless-dind rootless-docker.yml
		progress_event rootless-dind "done"
		evidence_leg rootless-dind
	fi
	# Say where the evidence went while the operator is still here. The window is
	# billable and cannot be replayed, so a reading nobody can find afterwards
	# cost the same as one never taken.
	if [[ -n "${RELEASE_READINGS_FILE}" && -s "${RELEASE_READINGS_FILE}" ]]; then
		echo "Soak readings recorded to ${RELEASE_READINGS_FILE}."
		echo "  Render them as plan table rows with:"
		echo "    ${SCRIPT_DIR}/soak-readings.sh --file ${RELEASE_READINGS_FILE}"
	fi

	# The verdict a stable tag needs is CI's: validate-candidate.yml uploads
	# GATE_EVIDENCE_FILE as this run's artifact, and publish.yml reads it there
	# (check-validated-candidate.sh), so nothing is written to the repository.
	progress_event gate "done" "legs PASSED for ${GAG_IMAGE_TAG}: ${GATE_LEGS[*]}"
	echo ""
	echo "Validation gate PASSED for ${GAG_IMAGE_TAG}: ${GATE_LEGS[*]}."
	if [[ -n "${GATE_EVIDENCE_FILE:-}" && -s "${GATE_EVIDENCE_FILE}" ]]; then
		echo "  Evidence for publish: ${GATE_EVIDENCE_FILE}."
		echo "  Which legs the candidate still needs: scripts/release/check-validated-candidate.sh <stable-tag>"
	else
		echo "  A local run records nothing publish reads: a stable tag needs the legs"
		echo "  passed by validate-candidate.yml in CI."
	fi
	echo "Teardown runs next (scales dogfood back to 0 nodes at rest)."
}

# scripts/dogfood/validate-release-test.sh sources this file to exercise
# dispatch_e2e_run and the other steps in isolation (they gate an hour-long
# billable run, so their failure modes are asserted rather than discovered
# live). Only a direct invocation runs the gate.
[[ -n "${VALIDATE_RELEASE_LIB_ONLY:-}" ]] || main "$@"
