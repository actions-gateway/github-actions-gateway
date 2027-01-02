#!/usr/bin/env bash
#
# Unit tests for scripts/dogfood/start.sh: wait_agc_rollout, the readiness wait
# that gates every dogfood bring-up.
#
# The wait must track the Deployment's rollout, never a pod selector, which
# turns a successful AGC rollout into a failed bring-up that looks like a
# genuine timeout (wait_agc_rollout says how).
# The script is sourced with START_LIB_ONLY=1 so main() does not run; `kubectl`
# is stubbed, so no cluster.
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
START_LIB_ONLY=1
export START_LIB_ONLY
# shellcheck source=scripts/dogfood/start.sh
source "${REPO_ROOT}/scripts/dogfood/start.sh"

WORKDIR="$(mktemp -d)"
trap 'rm -rf "${WORKDIR}"' EXIT

fails=0

# Stub kubectl: logs its argv so a test can assert what was called, and answers
# `get deployment/...` from GET_EXITS — a queue of exit codes modelling "absent,
# absent, then created". The last entry repeats once the queue is exhausted.
KUBECTL_LOG="${WORKDIR}/kubectl.log"
GET_EXITS_FILE="${WORKDIR}/get-exits"
ROLLOUT_EXIT=0
reset_kubectl() {
	printf '%s\n' "$@" >"${GET_EXITS_FILE}"
	: >"${KUBECTL_LOG}"
	ROLLOUT_EXIT=0
}
kubectl() {
	printf '%s\n' "$*" >>"${KUBECTL_LOG}"
	case "$*" in
	*"rollout status"*) return "${ROLLOUT_EXIT}" ;;
	*get\ deployment/*)
		local head
		head="$(head -n 1 "${GET_EXITS_FILE}")"
		if (($(wc -l <"${GET_EXITS_FILE}") > 1)); then
			tail -n +2 "${GET_EXITS_FILE}" >"${GET_EXITS_FILE}.next"
			mv "${GET_EXITS_FILE}.next" "${GET_EXITS_FILE}"
		fi
		return "${head}"
		;;
	esac
	return 0
}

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

# Loop pacing only — the absent-Deployment test otherwise takes 120 real seconds.
sleep() { :; }

echo "scripts/dogfood/start-test.sh"

# --- start.sh sources the shared GMC helper ----------------------------------
#
# It calls wait_for_gmc before applying anything the validating webhooks have to
# admit, and a missing `source` line fails only at runtime, with `command not
# found` on a cluster that is otherwise fine. `bash -n` cannot see it and the
# helper's own suite does not know who calls it, so the seam is asserted here.
# What the helper then does is scripts/dogfood/gmc-test.sh's subject.

check "sources lib/gmc.sh, so wait_for_gmc resolves" \
	"function" "$(type -t wait_for_gmc || true)"

# --- the rollout is tracked by Deployment, never by a pod selector ------------

reset_kubectl 0
wait_agc_rollout gag-dogfood dogfood-agc >/dev/null 2>&1
log="$(cat "${KUBECTL_LOG}")"
check_contains "waits on the Deployment's rollout" \
	"rollout status deployment/dogfood-agc" "${log}"
check_contains "scopes the wait to the tenant namespace" \
	"-n gag-dogfood" "${log}"
# The regression guard: a pod-label wait is what reports a healthy rollout as a
# timeout, because it selects the terminating pod of the outgoing ReplicaSet.
check_not_contains "never waits on a pod label selector" \
	"--for=condition=Ready pod" "${log}"

# --- an absent Deployment is polled for, not fast-failed ---------------------

# rollout status fast-fails "not found", so a Deployment the GMC has not created
# yet must be waited for rather than treated as a failure on the first look.
reset_kubectl 1 1 1 0
wait_agc_rollout gag-dogfood dogfood-agc >/dev/null 2>&1
rc=$?
check "polls until the GMC creates the Deployment" "0" "${rc}"
check_contains "still reaches the rollout wait" \
	"rollout status deployment/dogfood-agc" "$(cat "${KUBECTL_LOG}")"

# --- a Deployment that never appears fails, and says why ---------------------

reset_kubectl 1
set +e
err="$(wait_agc_rollout gag-dogfood dogfood-agc 2>&1 >/dev/null)"
rc=$?
set -e
check "fails when the Deployment never appears" "1" "${rc}"
check_contains "names the missing Deployment" \
	"no deployment/dogfood-agc" "${err}"
check_not_contains "does not wait on a rollout that cannot exist" \
	"rollout status" "$(cat "${KUBECTL_LOG}")"

# --- a genuinely failed rollout still fails ----------------------------------

# The fix must not convert a real rollout failure into a pass.
reset_kubectl 0
ROLLOUT_EXIT=1
set +e
wait_agc_rollout gag-dogfood dogfood-agc >/dev/null 2>&1
rc=$?
set -e
check "propagates a failed rollout" "1" "${rc}"

# --- routing: every dispatch carries its runner; the variable is optional -----
#
# A workflow's GITHUB_TOKEN cannot write repository variables, so the release
# gate running in CI sets GAG_ROUTE_VARS=0. The dispatches must still
# reach the scale set, which is why each one names it through `runner` rather
# than relying on vars.GAG_RUNNER having been set first.

GH_LOG="${WORKDIR}/gh.log"
gh() { printf '%s\n' "$*" >>"${GH_LOG}"; }
REPO=owner/name

: >"${GH_LOG}"
route_ci >/dev/null
log="$(cat "${GH_LOG}")"
check_contains "sets vars.GAG_RUNNER by default" "variable set GAG_RUNNER" "${log}"
check_contains "routes the unit-test dispatch through its runner input" \
	"workflow run unit-test.yml -f target_gag=true -f runner=\"gag-ci-scaleset\"" "${log}"
check_contains "routes the integration-test dispatch through its runner input" \
	"workflow run integration-test.yml -f target_gag=true -f runner=\"gag-ci-scaleset\"" "${log}"

: >"${GH_LOG}"
GAG_ROUTE_VARS=0 route_ci >/dev/null
log="$(cat "${GH_LOG}")"
check_not_contains "GAG_ROUTE_VARS=0 writes no repository variable" "variable set" "${log}"
check_contains "GAG_ROUTE_VARS=0 still dispatches onto the scale set" \
	"workflow run unit-test.yml -f target_gag=true -f runner=\"gag-ci-scaleset\"" "${log}"

# --- an expired runner image stops the bring-up ------------------------------

IMAGE_RC=0
kubectl() {
	printf '%s' "ghcr.io/octo/runner:2.337.0"
	return "${IMAGE_RC}"
}
RUNNER_EXPIRES="2020-01-01T00:00:00Z"
gh() { echo "${RUNNER_EXPIRES}"; }
set +e
out="$(check_deployed_runner_image 2>&1)"
rc=$?
set -e
check "fails on an expired deployed runner image" "1" "${rc}"
check_contains "says how to replace it" "DOGFOOD_RUNNER_IMAGE" "${out}"

RUNNER_EXPIRES="none"
set +e
check_deployed_runner_image >/dev/null 2>&1
rc=$?
IMAGE_RC=1
out="$(check_deployed_runner_image 2>&1)"
unread_rc=$?
set -e
check "passes a supported deployed runner image" "0" "${rc}"
check "an unreadable template does not stop the bring-up" "0" "${unread_rc}"
check_contains "an unreadable template is reported" "could not read the deployed runner image" "${out}"

if ((fails > 0)); then
	echo "${fails} failure(s)" >&2
	exit 1
fi
echo "all start.sh tests passed"
