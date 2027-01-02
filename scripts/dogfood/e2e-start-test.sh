#!/usr/bin/env bash
#
# Unit tests for scripts/dogfood/e2e-start.sh: the on-demand e2e tenant bring-up
# — pool sizing, the overlay apply, the AGC readiness wait, and the routing flip
# the wait gates.
#
# The readiness wait is the bring-up's verdict and fails silently both ways. A
# healthy tenant reads as timed out when the wait selects pods instead of the
# rollout, runs before the apply that creates the CR, or follows a resize that
# dropped the system pool below what the deployed tenant AGCs need. And a wait
# whose failure does not abort would flip repo-wide e2e routing onto a tenant
# that never came up, wedging every other session's CI.
#
# Sourced with E2E_START_LIB_ONLY=1 so main() does not run; `kubectl`, `gcloud`,
# `gh` and require_cmd are stubbed, so no cluster and no GitHub. The pool
# sizing runs for real against a stubbed gateway listing, so this covers the
# e2e-start.sh/lib/pool.sh seam.
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
E2E_START_LIB_ONLY=1
export E2E_START_LIB_ONLY
# shellcheck source=scripts/dogfood/e2e-start.sh
source "${REPO_ROOT}/scripts/dogfood/e2e-start.sh"

WORKDIR="$(mktemp -d)"
trap 'rm -rf "${WORKDIR}"' EXIT

fails=0

PROJECT=dogfood-proj
CLUSTER=gag-dogfood
ZONE=us-east1-b
REPO=octo/repo

# --- Stubs -----------------------------------------------------------------
#
# Every external command logs its argv to one shared file, so a test can assert
# both what was called and in what order — ordering is load-bearing here (a wait
# that runs before the apply, or a resize that runs after the wait, reports a
# healthy bring-up as a failure). The log is a file because main() runs in a
# subshell.
CALL_LOG="${WORKDIR}/calls.log"
GATEWAYS_FILE="${WORKDIR}/gateways"
WAIT_EXIT=0
AGENT_EXIT=0
ROLLOUT_EXIT=0
# The Dragonfly CA Secret: whether it exists, and the base64 ca.crt it holds.
SECRET_EXISTS=0
SECRET_CERT_B64=""
SEED_LOG=""

kubectl() {
	printf 'kubectl %s\n' "$*" >>"${CALL_LOG}"
	case "$*" in
	get\ secret*jsonpath*) printf '%s' "${SECRET_CERT_B64}" ;;
	logs\ --namespace\ gag-dragonfly*) printf '%s\n' "${SEED_LOG}" ;;
	get\ secret*) ((SECRET_EXISTS)) || return 1 ;;
	get\ actionsgateways*) cat "${GATEWAYS_FILE}" ;;
	get\ nodes*devic*) printf '%s' "${TUN_OFFERS}" ;;
	get\ nodes*gke-nodepool=e2e*) printf '%s' "${E2E_NODES}" ;;
	config\ current-context) echo "gke_${PROJECT}_${ZONE}_${CLUSTER}" ;;
	wait*konnectivity-agent*) return "${AGENT_EXIT}" ;;
	wait*) return "${WAIT_EXIT}" ;;
	rollout\ status*) return "${ROLLOUT_EXIT}" ;;
	esac
	return 0
}

gcloud() { printf 'gcloud %s\n' "$*" >>"${CALL_LOG}"; }
gh() {
	printf 'gh %s\n' "$*" >>"${CALL_LOG}"
	case "$*" in
	*runners/deprecations/*) echo "${RUNNER_EXPIRES}" ;;
	esac
}
# The registry: a pull token, then the status of the tag's manifest.
curl() {
	case "$*" in
	*ghcr.io/token*) echo '{"token":"t"}' ;;
	*) printf '%s' "${IMAGE_STATUS}" ;;
	esac
}
helm() { printf 'helm %s\n' "$*" >>"${CALL_LOG}"; }
require_cmd() { :; }

# reset_stubs NAMESPACE... — arm the gateway listing with the given namespaces
# (one ActionsGateway each) and restore the default knobs.
reset_stubs() {
	printf '%s\n' "$@" >"${GATEWAYS_FILE}"
	: >"${CALL_LOG}"
	WAIT_EXIT=0
	AGENT_EXIT=0
	ROLLOUT_EXIT=0
	RUNNER_EXPIRES=none
	IMAGE_STATUS=200
	E2E_VARIANT=kata
	E2E_MIRROR_BACKEND=distribution
	E2E_SYSTEM_NODES=2
	SECRET_EXISTS=0
	SECRET_CERT_B64="$(printf -- '-----BEGIN CERTIFICATE-----\nx\n' | base64)"
	SEED_LOG='INFO dragonfly-client/src/proxy/mod.rs:119: load registry cert success'
	E2E_NODES=""
	TUN_OFFERS=100
	TUN_NODE_TIMEOUT=0
	unset E2E_ROUTE_VAR
	unset REGISTRY_MIRROR_PERSISTENT
	unset E2E_DRAGONFLY_NODES
}

# run_main — run main() in a subshell and record its status in MAIN_RC and its
# combined output in MAIN_OUT.
#
# The subshell must not be an operand of `||` or `if`: bash suppresses errexit
# inside such a subshell even when it re-runs `set -e` itself (measured, bash
# 5.3), which would let main() sail past a failed `kubectl wait` and make the
# abort assertions below pass vacuously. Hence set +e around a plain call.
MAIN_RC=0
MAIN_OUT=""
run_main() {
	set +e
	(
		set -e
		main
	) >"${WORKDIR}/main.out" 2>&1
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

# resize_nodes — the --num-nodes value the resize was called with.
resize_nodes() {
	local line
	line="$(call_line 'clusters resize')"
	if [[ "${line}" =~ --num-nodes=([0-9]+) ]]; then
		echo "${BASH_REMATCH[1]}"
	else
		echo none
	fi
}

echo "scripts/dogfood/e2e-start-test.sh"

# --- the readiness wait tracks the tenant gateway, not a pod selector --------

reset_stubs gag-dogfood gag-dogfood-ci
run_main
check "a healthy bring-up succeeds" 0 "${MAIN_RC}"
# Needle the namespace too: e2e-start.sh makes a second `kubectl wait`, for the
# registry mirror, and call_line returns the first match.
wait_call="$(call_line 'kubectl wait --namespace gag-dogfood-e2e')"
check_contains "waits on the tenant gateway's Ready condition" \
	"--for=condition=Ready actionsgateway/dogfood-e2e" "${wait_call}"
check_contains "scopes the wait to the e2e tenant namespace" \
	"--namespace gag-dogfood-e2e" "${wait_call}"
check_contains "bounds the wait" "--timeout=" "${wait_call}"
# The rc.3 regression shape: a pod selector matches the outgoing ReplicaSet's
# terminating pod, so it burns the whole timeout and then reports every selected
# pod — the healthy new one included — as timed out.
check_not_contains "never waits on a pod label selector" \
	"condition=Ready pod" "${wait_call}"

# --- ordering: the wait can only tell the truth if it runs last --------------

# The gateway CR does not exist until the overlay is applied, and `kubectl wait`
# on an absent named resource fails immediately rather than waiting for it.
check_before "applies the overlay before waiting on it" \
	"apply -k" "kubectl wait --namespace gag-dogfood-e2e"
# The AGC has nowhere to schedule until the pool has grown, so a resize after
# the wait leaves it Pending for the whole timeout.
check_before "grows the system pool before waiting for the AGC" \
	"clusters resize" "kubectl wait --namespace gag-dogfood-e2e"
# Nothing may mutate a cluster before the context is pinned and verified.
check_before "pins the cluster context before the resize" \
	"config current-context" "clusters resize"
check_contains "pins the project on the resize" "--project=${PROJECT}" \
	"$(call_line 'clusters resize')"
check_contains "pins the zone on the resize" "--zone=${ZONE}" \
	"$(call_line 'clusters resize')"

# --- the resize never drops below the size the deployed AGCs need ------------

check "sizes to the e2e window default when it covers the tenants" \
	2 "$(resize_nodes)"

# Three always-on tenants need three nodes; resizing to the bare e2e default
# would evict a tenant AGC, and the eviction reads as an e2e wait timeout.
reset_stubs gag-dogfood gag-dogfood-ci gag-dogfood-three
run_main
check "never resizes below the derived running size" 3 "$(resize_nodes)"

# The on-demand e2e AGC packs into the non-first nodes' headroom, so its own
# namespace must not inflate the count and strand a billable node.
reset_stubs gag-dogfood gag-dogfood-ci gag-dogfood-e2e
run_main
check "excludes the e2e tenant from the derived size" 2 "$(resize_nodes)"

reset_stubs gag-dogfood gag-dogfood-ci
E2E_SYSTEM_NODES=5
run_main
check "honors an explicit size above the derived one" 5 "$(resize_nodes)"

# --- a failed wait aborts, and never leaves routing on a tenant that is down --

# The direction that hurts most: reporting a broken tenant as ready. With
# repo-wide routing opted into, a wait whose failure did not abort would point
# every other session's e2e jobs at an AGC that never came up.
reset_stubs gag-dogfood gag-dogfood-ci
WAIT_EXIT=1
E2E_ROUTE_VAR=1
run_main
check "a failed readiness wait fails the bring-up" 1 "${MAIN_RC}"
check_not_contains "never routes e2e jobs at a tenant that is not Ready" \
	"variable set" "$(cat "${CALL_LOG}")"

# --- routing is opt-in ------------------------------------------------------

reset_stubs gag-dogfood gag-dogfood-ci
run_main
check "the default bring-up succeeds" 0 "${MAIN_RC}"
check_not_contains "leaves repo-wide routing untouched by default" \
	"variable set" "$(cat "${CALL_LOG}")"
check_contains "prints the run-scoped dispatch instead" \
	"-f runner=" "${MAIN_OUT}"

reset_stubs gag-dogfood gag-dogfood-ci
E2E_ROUTE_VAR=1
run_main
route_call="$(call_line 'variable set')"
check_contains "opts into the repo-wide window on request" \
	"variable set GAG_E2E_RUNNER" "${route_call}"
# A single JSON string, not the Classic multi-label array: both routing paths
# resolve it through fromJSON, and it must equal the RunnerSet's one runnerLabel
# or dispatched jobs queue forever unmatched.
check_contains "routes to the scale set as a single JSON string" \
	'--body "gag-ci-e2e"' "${route_call}"
check_before "flips routing only after the tenant is Ready" \
	"kubectl wait --namespace gag-dogfood-e2e" "variable set"

# --- the registry pull-through cache comes up with the tenant ---------

reset_stubs gag-dogfood gag-dogfood-ci
run_main
mirror_apply="$(call_line 'deploy/registry-mirror')"
check_contains "applies the registry pull-through cache" \
	"apply -k" "${mirror_apply}"
check_not_contains "renders the ephemeral base by default" \
	"registry-mirror/overlays/persistent" "${mirror_apply}"
check_contains "waits on the mirror deployments by label" \
	"-l app=registry-mirror" \
	"$(call_line 'kubectl rollout status --namespace gag-registry-mirror')"
# Five image pulls must not queue in front of the bring-up's own verdict.
check_before "waits for the AGC before applying the mirror" \
	"actionsgateway/dogfood-e2e" "deploy/registry-mirror"

reset_stubs gag-dogfood gag-dogfood-ci
REGISTRY_MIRROR_PERSISTENT=1
run_main
check_contains "renders the persistent overlay on opt-in" \
	"deploy/registry-mirror/overlays/persistent" \
	"$(call_line 'deploy/registry-mirror')"

# Routing is the first point at which a job can reach this tenant, so the mirror
# has to be up before it flips — otherwise the first routed job races the cache.
reset_stubs gag-dogfood gag-dogfood-ci
E2E_ROUTE_VAR=1
run_main
check_before "brings the mirror up before routing sends a job" \
	"gag-registry-mirror" "variable set"

# --- the isolation variant selects its overlay, and is validated first -------

reset_stubs gag-dogfood gag-dogfood-ci
run_main
check_contains "applies the kata overlay by default" \
	"deploy/dogfood-e2e/overlays/kata" "$(call_line 'apply -k')"

reset_stubs gag-dogfood gag-dogfood-ci
E2E_VARIANT=dind
run_main
check_contains "applies the dind overlay on opt-in" \
	"deploy/dogfood-e2e/overlays/dind" "$(call_line 'apply -k')"

reset_stubs gag-dogfood gag-dogfood-ci
E2E_VARIANT=rootless-buildkit
run_main
check_contains "applies the rootless-buildkit overlay when asked" \
	"deploy/dogfood-e2e/overlays/rootless-buildkit" "$(call_line 'apply -k')"
check_contains "deletes the allow-all egress policy on the rootless-buildkit lane" \
	"delete networkpolicy e2e-open-egress" "$(cat "${CALL_LOG}")"
check_contains "points the operator at the workflow that variant can run" \
	"gh workflow run rootless-build.yml" "${MAIN_OUT}"

check_not_contains "leaves the e2e pool to the autoscaler on a variant that needs no device" \
	"--node-pool=e2e" "$(cat "${CALL_LOG}")"

reset_stubs gag-dogfood gag-dogfood-ci
E2E_VARIANT=rootless-dind
run_main
check "a rootless-dind window starts" 0 "${MAIN_RC}"
check_contains "applies the rootless-dind overlay when asked" \
	"deploy/dogfood-e2e/overlays/rootless-dind" "$(call_line 'apply -k')"
check_contains "deletes the allow-all egress policy on the rootless-dind lane" \
	"delete networkpolicy e2e-open-egress" "$(cat "${CALL_LOG}")"
check_contains "starts the first e2e node, which the autoscaler cannot" \
	"--node-pool=e2e --num-nodes=1" "$(cat "${CALL_LOG}")"
check_before "applies the device plugin before waiting for the device" \
	"overlays/rootless-dind" "devic"
check_contains "points the operator at the rootless-dind workflow" \
	"gh workflow run rootless-docker.yml" "${MAIN_OUT}"

reset_stubs gag-dogfood gag-dogfood-ci
E2E_VARIANT=rootless-dind
E2E_NODES=$'node/a\nnode/b'
run_main
check_not_contains "never shrinks an e2e pool that has nodes" \
	"--node-pool=e2e" "$(cat "${CALL_LOG}")"

reset_stubs gag-dogfood gag-dogfood-ci
E2E_VARIANT=rootless-dind
TUN_OFFERS=0
run_main
check "a node that never offers the device fails the start" 1 "${MAIN_RC}"
check_contains "  ...and says where to look" "gag-rootless-dind-nodes" "${MAIN_OUT}"

reset_stubs gag-dogfood gag-dogfood-ci
E2E_VARIANT=bogus
run_main
check "rejects an unknown isolation variant" 1 "${MAIN_RC}"
check_contains "names the rejected variant" "bogus" "${MAIN_OUT}"
# Rejecting after the resize would leave a billable node pool grown for a run
# that cannot happen.
check_not_contains "rejects before any cluster mutation" \
	"clusters resize" "$(cat "${CALL_LOG}")"
check_not_contains "rejects before applying an overlay" \
	"apply -k" "$(cat "${CALL_LOG}")"

# --- the GMC rollout is waited for before the tenant apply -------------------
#
# The apply is converted by GMC's webhook, so from the 0-node at-rest state it
# fails with `no endpoints available for service "webhook-service"` unless GMC
# has rolled out first. Both the wait's presence and its position are asserted:
# placed before the resize it would wait on a cluster with no node to schedule
# GMC on, and placed after the apply it would not gate anything.

reset_stubs gag-dogfood gag-dogfood-ci
run_main
check_contains "waits for the GMC rollout" \
	"rollout status deployment/gmc-controller-manager" "$(cat "${CALL_LOG}")"
check_before "waits for GMC only once a node exists to schedule it" \
	"clusters resize" "rollout status"
check_before "waits for GMC before the apply its webhook converts" \
	"rollout status" "apply -k"

# The failure direction: a GMC that never rolls out must abort the bring-up
# rather than let the apply fail on the webhook message that names the
# dataplane instead of the cause.
reset_stubs gag-dogfood gag-dogfood-ci
ROLLOUT_EXIT=1
E2E_ROUTE_VAR=1
run_main
check "a failed GMC rollout fails the bring-up" 1 "${MAIN_RC}"
check_not_contains "never applies the tenant without the validating webhooks" \
	"apply -k" "$(cat "${CALL_LOG}")"
check_not_contains "never routes e2e jobs when GMC is down" \
	"variable set" "$(cat "${CALL_LOG}")"

# With no konnectivity agent the same apply fails while the rollout reads
# complete.
reset_stubs gag-dogfood gag-dogfood-ci
run_main
check_before "waits for a konnectivity agent before the apply its webhook admits" \
	"deployment/konnectivity-agent" "apply -k"

reset_stubs gag-dogfood gag-dogfood-ci
AGENT_EXIT=1
run_main
check "no ready konnectivity agent fails the bring-up" 1 "${MAIN_RC}"
check_not_contains "never applies the tenant with no agent ready" \
	"apply -k" "$(cat "${CALL_LOG}")"

# --- the Kata lane's open-egress policy is deleted, not merely unmanifested ---
#
# `kubectl apply -k` does not prune and e2e-stop.sh leaves the tenant's
# NetworkPolicies standing, so a cluster that ever applied the allow-all policy
# keeps it unless e2e-start.sh deletes it (enforce_mirror_only_egress). Both
# directions are asserted: the dind overlay OWNS that policy, so deleting it
# there would revoke its egress right after the apply created it.

reset_stubs gag-dogfood gag-dogfood-ci
run_main
check_contains "deletes the allow-all egress policy on the Kata lane" \
	"delete networkpolicy e2e-open-egress" "$(cat "${CALL_LOG}")"
check_contains "scopes that delete to the e2e tenant" \
	"--namespace gag-dogfood-e2e" "$(call_line 'delete networkpolicy')"
check_contains "tolerates the policy already being gone" \
	"--ignore-not-found" "$(call_line 'delete networkpolicy')"
check_before "deletes it after the apply, which cannot recreate it" \
	"apply -k" "delete networkpolicy"

reset_stubs gag-dogfood gag-dogfood-ci
E2E_VARIANT=dind
run_main
check "the dind bring-up succeeds" 0 "${MAIN_RC}"
check_not_contains "never deletes the dind lane's own egress policy" \
	"delete networkpolicy" "$(cat "${CALL_LOG}")"

# --- the Dragonfly back end is opt-in, and comes up before the mirrors --

reset_stubs gag-dogfood gag-dogfood-ci
run_main
check_not_contains "the default backend never applies Dragonfly" \
	"deploy/dragonfly-core" "$(cat "${CALL_LOG}")"
check_not_contains "the default backend never mints a CA" \
	"helm " "$(cat "${CALL_LOG}")"

reset_stubs gag-dogfood gag-dogfood-ci
E2E_MIRROR_BACKEND=dragonfly
run_main
check "the dragonfly bring-up succeeds" 0 "${MAIN_RC}"
check_contains "applies the Dragonfly back end" \
	"apply -k ${REPO_ROOT}/deploy/dragonfly-core" "$(cat "${CALL_LOG}")"
check_contains "renders the mirrors with the Dragonfly component" \
	"deploy/registry-mirror/overlays/dragonfly" "$(call_line 'apply -k '"${REPO_ROOT}"'/deploy/registry-mirror')"
# A registry container pings its upstream through the seed peer while starting
# and exits when it cannot, so the seed peer has to be serving first.
check_before "waits for Dragonfly before applying the mirrors" \
	"rollout status --namespace gag-dragonfly" "deploy/registry-mirror/overlays/dragonfly"
check_contains "mints the CA when its Secret is absent" \
	"helm template dragonfly-proxy-ca" "$(cat "${CALL_LOG}")"
check_contains "gives the mirrors the certificate as a ConfigMap" \
	"create configmap dragonfly-proxy-ca --namespace gag-registry-mirror" "$(cat "${CALL_LOG}")"
# Over the whole log: the PEM spans lines, so a flag after it is not on the
# call's first line. The helm stub logs no rendered content, so ca.key cannot
# appear any other way.
check_not_contains "never hands the mirrors the key" \
	"ca.key" "$(cat "${CALL_LOG}")"
# apply would copy the key into a last-applied-configuration annotation.
check_contains "creates the CA rather than applying it" \
	"kubectl create -f -" "$(cat "${CALL_LOG}")"
# A restarted deployment still reports Available from its old pod; rollout
# status after the restart is what waits for the new one.
check_before "waits on the seed peer's rollout after restarting it" \
	"rollout restart deployment --namespace gag-dragonfly" "rollout status --namespace gag-dragonfly"
# Both sides load the CA at startup, so a fresh one means restarting both.
check_contains "restarts the seed peer onto a new CA" \
	"rollout restart deployment --namespace gag-dragonfly" "$(cat "${CALL_LOG}")"
check_contains "restarts the mirrors onto a new CA" \
	"rollout restart deployment --namespace gag-registry-mirror" "$(cat "${CALL_LOG}")"

# Every render is a new key, so re-running a window must not rotate the CA
# under a seed peer and mirrors already trusting the old one.
reset_stubs gag-dogfood gag-dogfood-ci
E2E_MIRROR_BACKEND=dragonfly
SECRET_EXISTS=1
run_main
check "a re-run with the CA present succeeds" 0 "${MAIN_RC}"
check_not_contains "never re-mints an existing CA" \
	"helm template" "$(cat "${CALL_LOG}")"
check_contains "still re-syncs the mirrors' certificate from the Secret" \
	"create configmap dragonfly-proxy-ca" "$(cat "${CALL_LOG}")"
check_not_contains "never restarts anything when the CA is unchanged" \
	"rollout restart" "$(cat "${CALL_LOG}")"

# A Secret with no certificate would hand the mirrors an empty trust store,
# and every upstream fetch would then fail TLS long after this script reported
# success.
reset_stubs gag-dogfood gag-dogfood-ci
E2E_MIRROR_BACKEND=dragonfly
SECRET_EXISTS=1
SECRET_CERT_B64=""
run_main
check "a CA Secret without a certificate fails the bring-up" 1 "${MAIN_RC}"
check_not_contains "never applies the mirrors without a certificate" \
	"deploy/registry-mirror/overlays/dragonfly" "$(cat "${CALL_LOG}")"

# dfdaemon fails open on an unloadable registryMirror.cert: it logs an error and
# forwards to any upstream unverified, so its success line is the only signal.
reset_stubs gag-dogfood gag-dogfood-ci
E2E_MIRROR_BACKEND=dragonfly
SECRET_EXISTS=1
SEED_LOG='ERROR dragonfly-client/src/proxy/mod.rs:123: load registry cert failed: No such file or directory (os error 2)'
run_main
check "a seed peer that did not load its upstream CA bundle fails the bring-up" 1 "${MAIN_RC}"
check_not_contains "never applies the mirrors over an unverifying seed peer" \
	"deploy/registry-mirror/overlays/dragonfly" "$(cat "${CALL_LOG}")"

# Just after a rollout the old pod can still be listed, having loaded the old
# image's bundle: its success must not cover a new pod that failed open.
reset_stubs gag-dogfood gag-dogfood-ci
E2E_MIRROR_BACKEND=dragonfly
SECRET_EXISTS=1
SEED_LOG='[pod/dragonfly-seed-client-old/dfdaemon] INFO load registry cert success
[pod/dragonfly-seed-client-new/dfdaemon] ERROR load registry cert failed: No such file or directory (os error 2)'
run_main
check "a new seed pod failing open beside an old one that loaded fails the bring-up" 1 "${MAIN_RC}"
check_contains "reads every seed pod's whole log" \
	"logs --namespace gag-dragonfly -l app=dragonfly,component=seed-client --prefix --tail=-1" "$(cat "${CALL_LOG}")"

reset_stubs gag-dogfood gag-dogfood-ci
E2E_MIRROR_BACKEND=dragonfly
REGISTRY_MIRROR_PERSISTENT=1
run_main
check "rejects dragonfly with the persistent overlay" 1 "${MAIN_RC}"
check_not_contains "rejects that combination before any cluster mutation" \
	"clusters resize" "$(cat "${CALL_LOG}")"

# --- the Dragonfly node client is opt-in on top of the back end -------

reset_stubs gag-dogfood gag-dogfood-ci
E2E_MIRROR_BACKEND=dragonfly
run_main
check_not_contains "the Dragonfly back end alone never installs the node client" \
	"deploy/dragonfly-node" "$(cat "${CALL_LOG}")"

reset_stubs gag-dogfood gag-dogfood-ci
E2E_MIRROR_BACKEND=dragonfly
E2E_DRAGONFLY_NODES=1
run_main
check "the node-client bring-up succeeds" 0 "${MAIN_RC}"
check_contains "applies the node client" \
	"apply -k ${REPO_ROOT}/deploy/dragonfly-node" "$(cat "${CALL_LOG}")"
# The node clients register with the scheduler the back end brings up.
check_before "waits for the scheduler before applying the node client" \
	"rollout status --namespace gag-dragonfly deployment" "deploy/dragonfly-node"
check_contains "waits on the node client's rollout" \
	"rollout status --namespace gag-dragonfly-node daemonset/dragonfly-client" "$(cat "${CALL_LOG}")"

reset_stubs gag-dogfood gag-dogfood-ci
E2E_DRAGONFLY_NODES=1
run_main
check "rejects the node client without the Dragonfly back end" 1 "${MAIN_RC}"
check_not_contains "rejects that combination before any cluster mutation" \
	"clusters resize" "$(cat "${CALL_LOG}")"

reset_stubs gag-dogfood gag-dogfood-ci
E2E_MIRROR_BACKEND=bogus
run_main
check "rejects an unknown mirror backend" 1 "${MAIN_RC}"
check_contains "names the rejected backend" "bogus" "${MAIN_OUT}"
check_not_contains "rejects the backend before any cluster mutation" \
	"clusters resize" "$(cat "${CALL_LOG}")"

# --- an expired runner image stops the bring-up before it costs anything ------

for variant in kata dind; do
	reset_stubs gag-dogfood
	E2E_VARIANT="${variant}"
	RUNNER_EXPIRES="2020-01-01T00:00:00Z"
	run_main
	check "${variant}: fails on an expired runner image" 1 "${MAIN_RC}"
	check_contains "${variant}: names the file that pins it" \
		"overlays/${variant}/kustomization.yaml" "${MAIN_OUT}"
	check_not_contains "${variant}: fails before any cluster mutation" \
		"clusters resize" "$(cat "${CALL_LOG}")"
done

# --- so does an image the registry does not hold -------------------------------

for variant in kata dind; do
	reset_stubs gag-dogfood
	E2E_VARIANT="${variant}"
	IMAGE_STATUS=404
	run_main
	check "${variant}: fails on an unpublished image" 1 "${MAIN_RC}"
	check_contains "${variant}: names the file that pins the missing image" \
		"overlays/${variant}/kustomization.yaml pins it" "${MAIN_OUT}"
	check_not_contains "${variant}: a missing image fails before any cluster mutation" \
		"clusters resize" "$(cat "${CALL_LOG}")"
done

if ((fails > 0)); then
	echo "${fails} failure(s)" >&2
	exit 1
fi
echo "all e2e-start.sh tests passed"
