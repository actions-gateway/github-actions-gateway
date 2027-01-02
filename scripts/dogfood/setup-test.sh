#!/usr/bin/env bash
#
# Unit tests for scripts/dogfood/setup.sh: the one-time bootstrap that creates
# the dogfood cluster and its node pools, installs the v2 CRDs and the GAG
# chart, and provisions the gag-dogfood tenant.
#
# The script is idempotent by design, which makes its failures durable: every
# create is guarded by an exists check, so a flag left off the first run is
# skipped by every run after it and can only be repaired by deleting the
# resource. Asserted for --workload-pool on the cluster create and for the pool
# flags, including --disk-type=pd-standard, which keeps worker capacity off the
# regional SSD quota.
#
# Ordering: GAG_IMAGE_TAG is both the image tag and the git ref the CRD chart
# is archived from, so one ref keeps the schema and the code together, and the
# CRDs must reach the cluster before the GMC starts or it never enables its v2
# controllers.
#
# The App private key comes off the keychain through a pipe, so a miss yields an
# empty file, not an error: the read must abort, and the key must never reach
# argv.
#
# Sourced with SETUP_LIB_ONLY=1 so main() does not run; `gcloud`, `kubectl`,
# `helm`, `git`, `tar`, `security` and `xxd` are stubbed, so no cluster, no
# keychain and no billable create, and REPO_ROOT is repointed at a fixture tree
# so preflight runs a stub rather than the real validate-cluster.sh.
# confirm_or_exit and gke_get_credentials_and_verify run for real against those
# stubs: they are the two gates standing between a fat-fingered run and someone
# else's cluster.
#
# Deliberately untested, because the repoint puts the git-archive directory and
# the Athens overlay under the fake root: the CRD apply's --server-side
# --force-conflicts, `helm template --namespace gmc-system`, the chart's
# install namespace, and apply_quota's pod count.
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
# The stub rig below repoints REPO_ROOT at a fake tree, so the real one is kept
# here for the assertions that read the committed API types.
API_ROOT="${REPO_ROOT}"
SETUP_LIB_ONLY=1
export SETUP_LIB_ONLY
# shellcheck source=scripts/dogfood/setup.sh
source "${REPO_ROOT}/scripts/dogfood/setup.sh"

WORKDIR="$(mktemp -d)"
trap 'rm -rf "${WORKDIR}"' EXIT

fails=0

PROJECT=dogfood-proj
CLUSTER=gag-dogfood
ZONE=us-east1-b
REPO=octo/repo
APP_ID=3752347
INSTALLATION_ID=99887766
GAG_IMAGE_TAG=abc1234

# --- Stubs -----------------------------------------------------------------
#
# Every external command logs its argv to one shared file, so a test can assert
# both what was called and in what order — ordering carries most of the
# correctness argument here. The log is a file because main() runs in a
# subshell.
CALL_LOG="${WORKDIR}/calls.log"
export CALL_LOG
HELM_VALUES="${WORKDIR}/helm-values.yaml"
MANIFESTS="${WORKDIR}/manifests.yaml"

CLUSTER_EXISTS=1
POOLS_EXIST=1
CONTEXT=""
KEY_HEX="deadbeef"
EXISTING_RUNNER_IMAGE=""
RUNNER_EXPIRES="none"
CRD_STORED='["v2"]'
GMC_IS_READY=0
NODES=""
OOM_REPORTER_HELM_RC=0
PREFLIGHT_RC=0
export PREFLIGHT_RC

# preflight execs a path under REPO_ROOT, so it cannot be stubbed by a shell
# function. Repoint REPO_ROOT at a fixture tree holding a stub instead — every
# other use of it (the chart path, the git-archive dir, the Athens overlay) is
# an argument to a stubbed command, so the fake root is only ever logged.
FAKE_ROOT="${WORKDIR}/root"
mkdir -p "${FAKE_ROOT}/scripts/e2e"
cat >"${FAKE_ROOT}/scripts/e2e/validate-cluster.sh" <<'STUB'
#!/usr/bin/env bash
printf 'validate-cluster.sh\n' >>"${CALL_LOG}"
exit "${PREFLIGHT_RC:-0}"
STUB
chmod +x "${FAKE_ROOT}/scripts/e2e/validate-cluster.sh"
# The helm stub reads every --values file, and the reporter's is a committed
# one under REPO_ROOT, so the fake root carries the real file.
mkdir -p "${FAKE_ROOT}/deploy/dogfood-oom-reporter"
cp "${API_ROOT}/deploy/dogfood-oom-reporter/values.yaml" "${FAKE_ROOT}/deploy/dogfood-oom-reporter/"
REPO_ROOT="${FAKE_ROOT}"

gcloud() {
	printf 'gcloud %s\n' "$*" >>"${CALL_LOG}"
	case "$*" in
	container\ clusters\ describe*) return "${CLUSTER_EXISTS}" ;;
	container\ node-pools\ describe*) return "${POOLS_EXIST}" ;;
	esac
	return 0
}

kubectl() {
	printf 'kubectl %s\n' "$*" >>"${CALL_LOG}"
	case "$*" in
	config\ current-context) echo "${CONTEXT}" ;;
	# The keychain-free path reads back the two ids, never the key.
	get\ secret\ github-app-v1*)
		[[ "${APP_SECRET_PRESENT}" == 1 ]] || return 1
		case "$*" in
		*appId*) printf '%s' "${APP_SECRET_APP}" | base64 ;;
		*installationId*) printf '%s' "${APP_SECRET_INST}" | base64 ;;
		esac
		;;
	*get\ runnertemplate*) echo "${EXISTING_RUNNER_IMAGE}" ;;
	get\ crd*) printf '%s' "${CRD_STORED}" ;;
	get\ nodes*) printf '%s' "${NODES}" ;;
	# The applies read a manifest on stdin; drain it so the writer never sees a
	# closed pipe, and keep it so the rendered objects can be asserted on. Every
	# apply looks alike in argv, so log a marker for the tenant CR — the ordering
	# claims below are about it rather than about the CRD chart's own apply.
	*-f\ -*)
		cat >>"${MANIFESTS}.in"
		grep -q '^kind: ActionsGateway$' "${MANIFESTS}.in" \
			&& printf 'apply-tenant-cr\n' >>"${CALL_LOG}"
		grep -q 'name: gmc-system-critical-pods' "${MANIFESTS}.in" \
			&& printf 'apply-priorityclass-quota\n' >>"${CALL_LOG}"
		cat "${MANIFESTS}.in" >>"${MANIFESTS}"
		: >"${MANIFESTS}.in"
		;;
	esac
	return 0
}

# helm keeps the rendered values file: it is where the four image tags and the
# dogfood-specific chart overrides land, and none of them show up in argv.
helm() {
	printf 'helm %s\n' "$*" >>"${CALL_LOG}"
	if [[ "$*" == *"--install oom-reporter"* ]]; then
		return "${OOM_REPORTER_HELM_RC}"
	fi
	local prev="" arg
	for arg in "$@"; do
		if [[ "${prev}" == "--values" ]]; then
			cat "${arg}" >>"${HELM_VALUES}"
		fi
		prev="${arg}"
	done
	return 0
}

# install_crds git-archives the CRD chart at GAG_IMAGE_TAG and untars it. Both
# sides are stubbed; the ref it archived is the assertion.
git() { printf 'git %s\n' "$*" >>"${CALL_LOG}"; }
tar() { cat >/dev/null; }

# The keychain read and its hex decode. `security` is macOS-only and `xxd` is
# not on every runner, so both are stubbed rather than required — this suite
# asserts what is done with the key, never that the host can produce one.
security() {
	printf 'security %s\n' "$*" >>"${CALL_LOG}"
	printf '%s' "${KEY_HEX}"
}
xxd() { cat; }

# The runner end-of-life lookup; runner-image-test.sh covers the answers.
gh() {
	printf 'gh %s\n' "$*" >>"${CALL_LOG}"
	echo "${RUNNER_EXPIRES}"
}

require_cmd() { :; }
# GMC readiness is gmc.sh's, and gmc-test.sh covers it. Here it is a knob: the
# not-ready branch is what decides whether the rollout gets restarted.
gmc_ready() { return "${GMC_IS_READY}"; }
wait_for_gmc() { printf 'wait_for_gmc %s\n' "$*" >>"${CALL_LOG}"; }

# reset_stubs — restore the default knobs: a first run against a project with no
# cluster, a keychain holding a key, Webhook CRDs with a mintable CA,
# and no RunnerTemplate to read an image back from.
reset_stubs() {
	: >"${CALL_LOG}"
	: >"${HELM_VALUES}"
	: >"${MANIFESTS}"
	: >"${MANIFESTS}.in"
	CLUSTER_EXISTS=1
	POOLS_EXIST=1
	CONTEXT="gke_${PROJECT}_${ZONE}_${CLUSTER}"
	KEY_HEX="deadbeef"
	EXISTING_RUNNER_IMAGE=""
	RUNNER_EXPIRES="none"
	CRD_STORED='["v2"]'
	GMC_IS_READY=0
	NODES="node/gke-default-pool-1"
	OOM_REPORTER_HELM_RC=0
	PREFLIGHT_RC=0
	DOGFOOD_RUNNER_IMAGE=""
	ATHENS_PERSISTENT=0
	ASSUME_YES=1
	GAG_APP_KEY_FROM_CLUSTER=""
	unset GAG_CHART GAG_CHART_VERSION
	APP_SECRET_PRESENT=1
	APP_SECRET_APP="${APP_ID}"
	APP_SECRET_INST="${INSTALLATION_ID}"
}

# run_main — run main() in a subshell and record its status in MAIN_RC and its
# combined output in MAIN_OUT. stdin is closed so the confirmation prompt can
# never block, and reads as a refusal when ASSUME_YES is not set.
#
# The subshell must not be an operand of `||` or `if`: bash suppresses errexit
# inside such a subshell even when it re-runs `set -e` itself, which would let
# main() sail past a failed gate and make the abort assertions below pass
# vacuously. Hence set +e around a plain call.
MAIN_RC=0
MAIN_OUT=""
run_main() {
	set +e
	(
		set -e
		main
	) >"${WORKDIR}/main.out" 2>&1 </dev/null
	MAIN_RC=$?
	set -e
	MAIN_OUT="$(cat "${WORKDIR}/main.out")"
}

# --- Assertions -------------------------------------------------------------

check() {
	local name="$1" want="$2" got="$3"
	if [[ "${want}" == "${got}" ]]; then
		echo "ok   ${name}"
	else
		echo "FAIL ${name}: want '${want}', got '${got}'" >&2
		fails=$((fails + 1))
	fi
}

check_contains() {
	local name="$1" needle="$2" haystack="$3"
	if [[ "${haystack}" == *"${needle}"* ]]; then
		echo "ok   ${name}"
	else
		echo "FAIL ${name}: '${needle}' not in output" >&2
		fails=$((fails + 1))
	fi
}

check_not_contains() {
	local name="$1" needle="$2" haystack="$3"
	if [[ "${haystack}" != *"${needle}"* ]]; then
		echo "ok   ${name}"
	else
		echo "FAIL ${name}: '${needle}' unexpectedly present" >&2
		fails=$((fails + 1))
	fi
}

# call_index NEEDLE — 1-based position of the first call log line containing
# NEEDLE, or 0 when absent.
call_index() {
	local needle="$1" i=0 line
	while IFS= read -r line; do
		i=$((i + 1))
		if [[ "${line}" == *"${needle}"* ]]; then
			echo "${i}"
			return
		fi
	done <"${CALL_LOG}"
	echo 0
}

check_before() {
	local name="$1" first="$2" second="$3" a b
	a="$(call_index "${first}")"
	b="$(call_index "${second}")"
	if ((a > 0 && b > 0 && a < b)); then
		echo "ok   ${name}"
	else
		echo "FAIL ${name}: '${first}' at ${a}, '${second}' at ${b}" >&2
		fails=$((fails + 1))
	fi
}

# call_line NEEDLE — the first call log line containing NEEDLE, empty if absent.
call_line() { grep -m1 -F -- "$1" "${CALL_LOG}" || true; }

# calls_matching NEEDLE — every call log line containing NEEDLE.
calls_matching() { grep -F -- "$1" "${CALL_LOG}" || true; }

echo "scripts/dogfood/setup-test.sh"

# --- the happy path: a first run against an empty project --------------------

reset_stubs
run_main
check "a first run bootstraps cleanly" 0 "${MAIN_RC}"

# --- the cluster create, whose flags a re-run can never repair ---------------

cluster_create="$(call_line 'clusters create')"
# Workload Identity is control-plane-wide and a HARD prerequisite of the Part F
# e2e pool, whose --workload-metadata=GKE_METADATA is rejected with a 400
# without it. Its absence is invisible until e2e-setup.sh runs, months later,
# and is then repairable only by a separate control-plane update.
check_contains "enables Workload Identity on the cluster" \
	"--workload-pool=${PROJECT}.svc.id.goog" "${cluster_create}"
# GAG's whole tenant-isolation story is NetworkPolicy, which the default GKE
# dataplane does not enforce.
check_contains "creates a cluster whose CNI enforces NetworkPolicy" \
	"--enable-dataplane-v2" "${cluster_create}"

# --- the worker pools --------------------------------------------------------

worker_create="$(call_line 'node-pools create workers ')"
# Spot is the right default for routine CI: cheap, and a preemption just re-runs.
check_contains "makes the routine worker pool spot" "--spot" "${worker_create}"
# pd-balanced boot disks count against the 500 GB regional SSD quota, which
# capped this pool at ~4 nodes — a self-inflicted ceiling, not a real
# shortage. pd-standard counts against the 4096 GB DISKS_TOTAL_GB instead.
check_contains "keeps worker disks off the regional SSD quota" \
	"--disk-type=pd-standard" "${worker_create}"
check_contains "autoscales the worker pool from zero" "--min-nodes=0" "${worker_create}"
check_contains "lifts the worker ceiling to what the quota allows" \
	"--max-nodes=8" "${worker_create}"
# Nothing but worker pods belongs on a spot node: a preempted GMC or AGC is an
# outage, not a re-run.
check_contains "taints the worker pool for worker pods only" \
	"--node-taints=dedicated=workers:NoSchedule" "${worker_create}"

od_create="$(call_line 'node-pools create workers-od')"
# A benchmark wants a fixed, known node count. One run chased a job-starvation
# signal that turned out to be spot preemption dropping nodes 3->1 mid-burst;
# the run only became readable once it was pinned to a non-preemptible pool.
check_not_contains "keeps the benchmark pool off spot" "--spot" "${od_create}"
check_not_contains "never autoscales the benchmark pool" \
	"--enable-autoscaling" "${od_create}"
# Same taint as `workers`, so the identical worker-pod toleration schedules onto
# either pool.
check_contains "taints the benchmark pool the same way" \
	"--node-taints=dedicated=workers:NoSchedule" "${od_create}"

# --- idempotence: a re-run must not disturb what is live ---------------------

reset_stubs
CLUSTER_EXISTS=0
POOLS_EXIST=0
run_main
check "a re-run against a live cluster succeeds" 0 "${MAIN_RC}"
check_not_contains "never re-creates an existing cluster" \
	"clusters create" "$(cat "${CALL_LOG}")"
check_not_contains "never re-creates an existing node pool" \
	"node-pools create" "$(cat "${CALL_LOG}")"
# The installs are upserts, so a re-run must still reach them — that is what
# makes a partial failure safe to re-run.
check_contains "still upgrades the GAG chart on a re-run" \
	"upgrade --install gag" "$(call_line 'upgrade --install gag')"
check_contains "still applies the tenant CRs on a re-run" \
	"kind: ActionsGateway" "$(cat "${MANIFESTS}")"

# --- one ref for the image and the CRD schema --------------------------------

reset_stubs
GAG_IMAGE_TAG="feedface"
run_main
# The v2 alpha schema drifts between refs, and a CRD/image mismatch makes every
# reconcile fail validation — a stale githubAppRef CRD silently drops the
# credential and the AGC crash-loops on a missing App key. git-archive is what
# pins the chart to the image's ref rather than the local worktree.
check_contains "archives the CRD chart at the image ref" \
	"archive feedface charts/actions-gateway-crds-v2" "$(call_line 'archive')"
# wrapper is in this loop for a reason of its own: the chart's wrapper tag
# defaults to empty, which renders ghcr.io/.../wrapper:latest, a tag this
# registry never publishes, so worker injection would ImagePullBackOff.
for component in gmc agc proxy wrapper; do
	check_contains "pins the ${component} image to the same ref" \
		"tag: feedface" "$(grep -A2 "^${component}:" "${HELM_VALUES}")"
done
GAG_IMAGE_TAG=abc1234

# --- which chart is installed -------------------------------------------------

# By hand the checkout's chart is the default. It matches the images only when
# the checkout is at GAG_IMAGE_TAG, so a caller deploying another ref names one.
reset_stubs
run_main
check_contains "installs the checkout's chart by default" \
	"helm upgrade --install gag ${FAKE_ROOT}/charts/actions-gateway --namespace gmc-system" \
	"$(call_line 'upgrade --install gag')"

reset_stubs
GAG_CHART="oci://ghcr.io/octo/charts/actions-gateway"
GAG_CHART_VERSION="2.2.1-rc.1"
run_main
check_contains "installs a named chart at its version in the checkout's place" \
	"helm upgrade --install gag oci://ghcr.io/octo/charts/actions-gateway --version 2.2.1-rc.1 --namespace gmc-system" \
	"$(call_line 'upgrade --install gag')"
check_not_contains "  ...and never reads the checkout's chart" \
	"${FAKE_ROOT}/charts/actions-gateway" "$(calls_matching 'helm ')"
check_contains "  ...with the same image pins" "tag: abc1234" "$(grep -A2 '^gmc:' "${HELM_VALUES}")"

# Without a version helm picks one, which need not be the ref the images are at.
reset_stubs
GAG_CHART="oci://ghcr.io/octo/charts/actions-gateway"
run_main
check "refuses an OCI chart with no version" 1 "${MAIN_RC}"
check_contains "  ...and names the variable" "GAG_CHART_VERSION must name" "${MAIN_OUT}"
check "  ...before anything is created or installed" "" "$(cat "${CALL_LOG}")"

# --- the chart overrides dogfood cannot run without -------------------------

reset_stubs
run_main
# With a single GMC replica the chart's minAvailable: 1 permits zero voluntary
# disruptions, so the scale-to-0 stop can never drain the system node — it
# lingers Ready,SchedulingDisabled and keeps billing.
check_contains "disables the PodDisruptionBudget that would block scale-to-0" \
	"enabled: false" "$(grep -A1 '^podDisruptionBudget:' "${HELM_VALUES}")"
check_contains "runs a single GMC replica" "replicaCount: 1" "$(cat "${HELM_VALUES}")"
# Dogfood tracks pre-release code by git ref, which is a floating tag.
check_contains "permits the floating image tags dogfood installs by" \
	"allowFloatingImageTags: true" "$(cat "${HELM_VALUES}")"

# --- install ordering --------------------------------------------------------

check_before "preflights the cluster before installing anything" \
	"validate-cluster.sh" "upgrade --install gag"
# The GMC detects the v2 CRDs at startup and only then enables its v2
# controllers, so this order must not be reversed.
check_before "installs the v2 CRDs before the GMC that serves them" \
	"archive" "upgrade --install gag"
# A 1.x CRD's conversion webhook refuses the v2 apply until it is gone.
check_before "drops a 1.x conversion webhook before applying the v2 CRDs" \
	"patch crd actionsgateways.actions-gateway.com" "apply --server-side --force-conflicts"
# A failed render must not leave the webhook gone with no apply to follow it.
check_before "renders the v2 CRDs before dropping the webhook" \
	"helm template actions-gateway-crds-v2" "patch crd actionsgateways.actions-gateway.com"
check_before "verifies the cluster context before installing anything" \
	"config current-context" "upgrade --install gag"
check_before "verifies the cluster context before creating the App Secret" \
	"config current-context" "create secret"

# A preflight that fails must stop the install, not warn past it.
reset_stubs
PREFLIGHT_RC=1
run_main
check "a failed preflight fails the bootstrap" 1 "${MAIN_RC}"
check_not_contains "never installs onto a cluster that failed preflight" \
	"upgrade --install gag" "$(cat "${CALL_LOG}")"

# A CRD still storing an old version refuses the apply, and the webhook must still be
# there when it does.
reset_stubs
CRD_STORED='["v2beta1","v2"]'
run_main
check "a CRD storing an old version fails the bootstrap" 1 "${MAIN_RC}"
check_contains "names the CRD and what it stores" \
	'stores ["v2beta1","v2"]' "${MAIN_OUT}"
check_not_contains "leaves the webhook in place when it refuses" \
	"patch crd" "$(cat "${CALL_LOG}")"
check_not_contains "never applies the CRDs when it refuses" \
	"apply --server-side --force-conflicts" "$(cat "${CALL_LOG}")"

# --- the GMC rollout ---------------------------------------------------------

# A prior run can leave the ReplicaSet in pod-creation backoff from before the
# permitting quota existed; restarting clears it instead of waiting the backoff
# out.
reset_stubs
# Exit-code-valued, like every describe knob above: 1 is the failure status
# gmc_ready returns when the rollout has NOT completed.
GMC_IS_READY=1
run_main
check_contains "restarts a GMC that is not ready" \
	"rollout restart" "$(call_line 'rollout restart')"
# GKE — and any cluster with the restricted PriorityClass admission — only
# permits system-cluster-critical in a namespace holding a quota scoped to it;
# without one the GMC ReplicaSet fails pod creation outright. Assert the quota
# itself, not the two calls either side of it: an earlier revision compared
# `upgrade --install gag` against `wait_for_gmc`, an order install_gag's body
# guarantees whether or not the quota is applied at all, so deleting the whole
# block left the suite green.
check_contains "permits the system-critical PriorityClass in gmc-system" \
	"scopeName: PriorityClass" "$(cat "${MANIFESTS}")"
check_contains "scopes that permission to the GMC's own quota" \
	"name: gmc-system-critical-pods" "$(cat "${MANIFESTS}")"
check_before "permits the PriorityClass before waiting on the rollout" \
	"apply-priorityclass-quota" "wait_for_gmc"

reset_stubs
GMC_IS_READY=0
run_main
check_not_contains "never bounces a healthy GMC" \
	"rollout restart" "$(cat "${CALL_LOG}")"

# --- the App key: abort on a miss, and never through argv --------------------

reset_stubs
KEY_HEX=""
run_main
check "an empty keychain read fails the bootstrap" 1 "${MAIN_RC}"
check_not_contains "never creates a Secret from an empty key" \
	"create secret" "$(cat "${CALL_LOG}")"
check_contains "says the keychain read came back empty" \
	"private key from keychain is empty" "${MAIN_OUT}"

reset_stubs
KEY_HEX="0123456789abcdef"
run_main
secret_call="$(call_line 'create secret generic github-app-v1')"
check_contains "passes the private key by file" \
	"--from-file=privateKey=" "${secret_call}"
check_not_contains "never passes the private key through argv" \
	"--from-literal=privateKey" "${secret_call}"
check_not_contains "never puts key material on a command line" \
	"0123456789abcdef" "$(cat "${CALL_LOG}")"
# Read the path back rather than asserting on it directly: an empty capture
# would make the removal check below pass against `ls ""`, so it is checked
# first — otherwise a cascade from the assertion above turns this one vacuous.
pem_file="$(printf '%s\n' "${secret_call}" | sed -n 's/.*--from-file=privateKey=\([^ ]*\).*/\1/p')"
check_contains "names the key file it created the Secret from" "/" "${pem_file}"
check "cleans up the key temp file" "" "$(ls "${pem_file}" 2>/dev/null || true)"

# --- the App key without a keychain: CI reuses the cluster's Secret ----

reset_stubs
run_main
check_contains "the default path still reads the keychain" \
	"security find-generic-password" "$(cat "${CALL_LOG}")"

reset_stubs
GAG_APP_KEY_FROM_CLUSTER=1
run_main
check "reuses a matching in-cluster Secret" 0 "${MAIN_RC}"
check_not_contains "never touches the keychain when reusing" \
	"security " "$(cat "${CALL_LOG}")"
check_not_contains "never rebuilds the Secret when reusing" \
	"create secret" "$(cat "${CALL_LOG}")"

reset_stubs
GAG_APP_KEY_FROM_CLUSTER=1
APP_SECRET_PRESENT=0
run_main
check "fails when there is no Secret to reuse" 1 "${MAIN_RC}"
check_contains "says how to create the Secret" \
	"No github-app-v1 Secret in gag-dogfood to reuse" "${MAIN_OUT}"

reset_stubs
GAG_APP_KEY_FROM_CLUSTER=1
APP_SECRET_INST=11111111
run_main
check "fails when the Secret names another installation" 1 "${MAIN_RC}"
check_contains "names both installations" \
	"names App 3752347 installation 11111111,
but this run was given App 3752347 installation 99887766" "${MAIN_OUT}"
check_not_contains "never rebuilds a mismatched Secret" \
	"create secret" "$(cat "${CALL_LOG}")"

# --- the runner image, whose default is a footgun ----------------------------

# 1. Pinned explicitly.
reset_stubs
DOGFOOD_RUNNER_IMAGE="ghcr.io/octo/runner:build"
run_main
check_contains "pins the runner image when one is given" \
	"image: ghcr.io/octo/runner:build" "$(cat "${MANIFESTS}")"

# 2. Unset, with a toolchain-pinned image already live. Resetting that back to
# the image-less upstream default makes `make` and Go vanish from every worker —
# a footgun that has cost a full validation cycle.
reset_stubs
EXISTING_RUNNER_IMAGE="ghcr.io/octo/runner:pinned-by-hand"
run_main
check_contains "preserves a live runner image when none is given" \
	"image: ghcr.io/octo/runner:pinned-by-hand" "$(cat "${MANIFESTS}")"
check_contains "says the live image was preserved" \
	"preserving existing runner image" "${MAIN_OUT}"
# The read-back pins the context rather than trusting the active one: a parallel
# session sharing ~/.kube/config could have repointed it since get_credentials.
check_contains "pins the context on the runner image read-back" \
	"--context gke_${PROJECT}_${ZONE}_${CLUSTER}" "$(call_line 'get runnertemplate')"

# An expired live image is refused rather than preserved, before the run installs
# anything: its workers would connect and never receive a job.
reset_stubs
EXISTING_RUNNER_IMAGE="ghcr.io/octo/runner:2.337.0"
RUNNER_EXPIRES="2020-01-01T00:00:00Z"
run_main
check "refuses to preserve an expired runner image" "1" "${MAIN_RC}"
check_contains "says how to replace an expired runner image" \
	"Set DOGFOOD_RUNNER_IMAGE" "${MAIN_OUT}"
check_not_contains "an expired runner image stops the run before the install" \
	"helm " "$(cat "${CALL_LOG}")"

# 3. Unset with nothing live: stay image-less so the AGC gap-fills
# DefaultWorkerImage and injects the wrapper (the injection default).
reset_stubs
run_main
check_not_contains "stays image-less on a first run" \
	"image: ghcr.io" "$(cat "${MANIFESTS}")"

# --- the tenant objects ------------------------------------------------------

reset_stubs
run_main
manifests="$(cat "${MANIFESTS}")"
# v2 is ScaleSet-only and has no acquisitionProtocol field at all, so the
# protocol this tenant runs is now the API's by construction rather than a line
# in the manifest. Asserting the absence, because the field's presence is what
# broke a validation window: moving these CRs to v2beta1 left the
# v2alpha1 knob behind, and the apply died on strict decoding after the nodes
# were already up. See the reconciliation below for the general form.
# Matched as a spec key rather than as a substring: the heredoc reaches kubectl
# with its comments intact, and the comment explaining the absence names the
# field, so a substring test fails on the explanation.
check_not_contains "authors no v2alpha1-only acquisitionProtocol" \
	"acquisitionProtocol" "$(grep -E '^  [a-zA-Z]' "${MANIFESTS}")"
# maxWorkers is also the capacity advertised to GitHub on this path, so GitHub
# never assigns more jobs than the tenant can place — and it matches the pool's
# max-nodes.
check_contains "advertises the capacity the worker pool can place" \
	"maxWorkers: 8" "${manifests}"
# The sizing clamps are safety rails, not decoration: this tenant runs the
# project's real CI, so a derivation from noisy early samples must not starve a
# heavy job or ask for a pod no node can hold (an e2-standard-4 worker has ~3.4
# vCPU allocatable, so 3 schedules and 4 would not).
check_contains "floors the derived CPU request under a heavy job" \
	'cpu: "1"' "$(grep -A4 'minRequests:' "${MANIFESTS}")"
check_contains "caps the derived CPU request at what a node can hold" \
	'cpu: "3"' "$(grep -A3 'maxRequests:' "${MANIFESTS}")"
# The namespace markers: tenant=managed authorizes the GMC to operate here, and
# the security profile drives the Pod Security level it stamps.
label_call="$(call_line 'label namespace gag-dogfood')"
check_contains "marks the namespace as a managed tenant" \
	"actions-gateway.com/tenant=managed" "${label_call}"
check_contains "stamps the tenant's security profile" \
	"actions-gateway.com/security-profile=baseline" "${label_call}"
# Workers cannot reach proxy.golang.org (egress NetworkPolicy, and GKE DPv2 has
# no FQDN policy), so Go module fetches have to route through in-cluster Athens.
check_contains "routes worker module fetches through Athens" \
	"go-module-proxy.gag-dogfood.svc.cluster.local:3000" "${manifests}"
check_contains "waits for Athens before the tenant CRs land" \
	"rollout status deployment/athens" "$(call_line 'deployment/athens')"

# The persistent overlay keeps the module cache warm across scale-to-zero at the
# cost of a continuously-billed disk, so it is opt-in.
reset_stubs
ATHENS_PERSISTENT=1
run_main
check_contains "renders the persistent Athens overlay on request" \
	"deploy/athens/overlays/persistent" "$(call_line 'apply -k')"

# --- the tenant is authored at v2 --------------------------------------------

reset_stubs
run_main
check_contains "authors the tenant CRs at v2" \
	"apiVersion: actions-gateway.com/v2"$'\n' "$(cat "${MANIFESTS}")"$'\n'

# Every spec field these CRs author must exist on the v2 Go type, grepped from
# the kind's types file as a deliberate superset. Why, and what it cannot catch:
# docs/development/testing.md § A manifest the dogfood bootstrap renders is
# reconciled against the v2 types.
spec_keys() {
	awk -v want="$1" '
		/^kind:/ { kind = $2; inspec = 0 }
		/^spec:$/ { if (kind == want) inspec = 1; next }
		/^[^ \t#-]/ { inspec = 0 }
		inspec && /^  [a-zA-Z]/ { sub(/:.*/, "", $1); print $1 }
	' "${MANIFESTS}"
}

for kind in ActionsGateway RunnerTemplate RunnerSet; do
	types_file="${API_ROOT}/api/v2/$(echo "${kind}" | tr '[:upper:]' '[:lower:]')_types.go"
	tags="$(grep -o 'json:"[a-zA-Z][a-zA-Z0-9]*' "${types_file}" | cut -d'"' -f2 | sort -u)"
	keys="$(spec_keys "${kind}")"
	# An empty key list would pass every membership test below, so the render is
	# asserted to have produced something first.
	check_contains "${kind}: the render produced a spec to check" "true" \
		"$([[ -n "${keys}" ]] && echo true || echo false)"
	unknown=""
	while IFS= read -r key; do
		[[ -n "${key}" ]] || continue
		grep -qx "${key}" <<<"${tags}" || unknown="${unknown} ${key}"
	done <<<"${keys}"
	check "${kind}: every authored spec field exists on the v2 type" "" "${unknown}"
done

# Workers are pinned to the tainted pools, not only allowed onto them. The
# toleration alone leaves default-pool open to a worker, beside the GMC and AGC.
reset_stubs
run_main
runner_template="$(awk '
	/^kind: RunnerTemplate$/ { keep = 1 }
	keep && /^---$/ { exit }
	keep { print }
' "${MANIFESTS}")"
check_contains "pins workers to the worker pools by node affinity" \
	"key: cloud.google.com/gke-nodepool" "${runner_template}"
check_contains "pins workers to exactly the two tainted worker pools" \
	"values: [workers, workers-od]" "${runner_template}"

# --- nothing is written to a cluster that is not the target ------------------

reset_stubs
CONTEXT="gke_other-proj_us-west1-a_prod"
run_main
check "a context that is not the target fails the bootstrap" 1 "${MAIN_RC}"
check_not_contains "never installs GAG onto the wrong cluster" \
	"upgrade --install gag" "$(cat "${CALL_LOG}")"
check_not_contains "never creates the App Secret on the wrong cluster" \
	"create secret" "$(cat "${CALL_LOG}")"
check_not_contains "never applies tenant CRs to the wrong cluster" \
	"kind: ActionsGateway" "$(cat "${MANIFESTS}")"

# --- the confirmation gate ---------------------------------------------------

reset_stubs
run_main
check_contains "names the project being spent against" "${PROJECT}" "${MAIN_OUT}"
check_contains "names the cluster being written to" "${CLUSTER}" "${MAIN_OUT}"
check_contains "names the repo the tenant will serve" "${REPO}" "${MAIN_OUT}"

reset_stubs
unset ASSUME_YES
run_main
check "a declined confirmation fails the bootstrap" 1 "${MAIN_RC}"
check_not_contains "creates nothing when the confirmation is declined" \
	"clusters create" "$(cat "${CALL_LOG}")"
check_not_contains "installs nothing when the confirmation is declined" \
	"upgrade --install" "$(cat "${CALL_LOG}")"

# --- the oom-reporter, which no gate re-installs if this run drops it ---------

reset_stubs
run_main
reporter="$(call_line 'upgrade --install oom-reporter')"
check_contains "installs a released oom-reporter chart" \
	"oci://ghcr.io/actions-gateway/charts/oom-reporter --version ${OOM_REPORTER_VERSION}" "${reporter}"
check_contains "pins the reporter's image by digest" \
	"--set image.digest=sha256:" "${reporter}"
check_contains "takes a failed reporter change back while nodes are up" \
	"--rollback-on-failure" "${reporter}"
check_before "makes the reporter's namespace before the chart" \
	"label namespace oom-reporter pod-security.kubernetes.io/enforce=privileged" \
	"upgrade --install oom-reporter"
check_before "makes the tenant's namespace before the reporter's grants in it" \
	"label namespace gag-dogfood" "upgrade --install oom-reporter"
check_before "installs the reporter before the gateway that resolves by it" \
	"upgrade --install oom-reporter" "apply-tenant-cr"

reporter_values="$(cat "${API_ROOT}/deploy/dogfood-oom-reporter/values.yaml")"
check_contains "covers the tenant's namespace, which turns its guard on" \
	"  - gag-dogfood" "${reporter_values}"
check_contains "keeps the controller placeable on nodes that come and go" \
	"placement: Taints" "${reporter_values}"
# An allowlist, so the e2e pool is kept out by the line being there.
check_contains "keeps the agents to the pools the tenant uses, off e2e" \
	"values: [default-pool, workers, workers-od]" "${reporter_values}"

# At rest a waiting install would time out on a controller no node can run,
# and roll a first install back.
reset_stubs
NODES=""
run_main
check "a run with no nodes up still succeeds" 0 "${MAIN_RC}"
check_not_contains "does not wait for pods no node can run" \
	"--rollback-on-failure" "$(call_line 'upgrade --install oom-reporter')"
check_contains "says nothing was seen running" "nothing has been seen running" "${MAIN_OUT}"

reset_stubs
OOM_REPORTER_HELM_RC=1
run_main
check "a failed reporter install fails the bootstrap" 1 "${MAIN_RC}"
check_not_contains "never applies the tenant CRs after it" \
	"apply-tenant-cr" "$(cat "${CALL_LOG}")"

# --- missing configuration aborts before anything runs -----------------------

for missing in PROJECT CLUSTER ZONE REPO APP_ID INSTALLATION_ID; do
	reset_stubs
	# A nameref rather than eval: shellcheck can see the write through it, and
	# the value never round-trips through a string the shell re-parses.
	declare -n slot="${missing}"
	saved="${slot}"
	slot=""
	run_main
	check "an unset ${missing} fails the bootstrap" 1 "${MAIN_RC}"
	check_not_contains "creates nothing with ${missing} unset" \
		"clusters create" "$(cat "${CALL_LOG}")"
	slot="${saved}"
	unset -n slot
done

if ((fails > 0)); then
	echo "${fails} failure(s)" >&2
	exit 1
fi
echo "all setup.sh tests passed"
