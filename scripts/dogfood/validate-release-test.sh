#!/usr/bin/env bash
#
# Unit tests for scripts/dogfood/validate-release.sh: the pre-billable
# preflight_cosign (the local-tool check for the CRD smoke), dispatch_e2e_run
# (the run-scoped e2e dispatch) and the teardown-time failure diagnostics.
#
# preflight_cosign is tested because its failure is costly LATE: a missing
# .build/cosign aborts the CRD-smoke leg after a full cluster cycle. It
# therefore runs before any billable work, and the paths that regress (missing
# or overridden cosign) are asserted. dispatch_e2e_run carries the run-scoped routing
# (the `runner` input): a dispatch that dropped it would re-run the matrix on
# GitHub-hosted runners and validate nothing.
#
# The diagnostics: teardown's scale-to-0 evicts every pod and destroys the
# evidence that explains a failed gate. The snapshot must run on failure BEFORE
# the stop scripts, and a broken snapshot must never block the teardown.
#
# The reclaim is the one path that tears down a cluster the running process
# never scaled up, so its trigger has to be exactly an orphaned lease: a free
# target and a live gate must both leave the cluster alone, and the lease has
# to survive a reclaim that could not finish. lease-test.sh covers the lease
# states themselves; this covers what the gate does with each of them.
#
# Sourced with VALIDATE_RELEASE_LIB_ONLY=1 so main() does not run; `gh` is
# stubbed, so no network and no cluster.
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
VALIDATE_RELEASE_LIB_ONLY=1
export VALIDATE_RELEASE_LIB_ONLY
# Set before sourcing lib/lease.sh (via the gate): its default resolves under
# $HOME at source time, and no test may write there.
RELEASE_LEASE_DIR="${REPO_ROOT}/tmp/validate-release-test-lease.$$"
export RELEASE_LEASE_DIR
# The teardown assertions below drive real progress events. Disable the stream
# before sourcing so this suite cannot leave a status file behind claiming a
# failed gate — a sentinel started afterwards would read it and report one.
RELEASE_PROGRESS_FILE=""
export RELEASE_PROGRESS_FILE
# Scoped as well as disabled: progress_init removes RELEASE_STATUS_FILE whether
# or not the stream is on, so disabling the stream alone leaves the live default
# reachable from here.
RELEASE_STATUS_FILE="${REPO_ROOT}/tmp/validate-release-test-status.$$.json"
export RELEASE_STATUS_FILE
# shellcheck source=scripts/dogfood/validate-release.sh
source "${REPO_ROOT}/scripts/dogfood/validate-release.sh"
# The lease's API primitives, faked: teardown reads the lease, and a real read
# would fetch cluster credentials.
# shellcheck source=scripts/dogfood/lib/lease-fake.sh
source "${REPO_ROOT}/scripts/dogfood/lib/lease-fake.sh"

REPO="octo/repo"
E2E_POLL_INTERVAL=1 # keep the wait loop fast

WORKDIR="$(mktemp -d)"
# Scratch for the sections below the teardown tests, which shadow WORKDIR inside
# subshells (teardown deletes whatever it names) — a separate dir keeps those
# reads out of the shadowed variable.
SCRATCH="$(mktemp -d)"
trap 'rm -rf "${WORKDIR}" "${SCRATCH}" "${RELEASE_LEASE_DIR}"' EXIT

fails=0

# Stub replacing the `gh` touchpoints: it logs its argv (so a test can assert
# what was dispatched) and consumes the GH_OUTPUTS queue, repeating the last
# entry once exhausted — so a test scripts only the outputs that differ. `EMPTY`
# prints nothing.
GH_LOG="${WORKDIR}/gh.log"
GH_OUTPUTS_FILE="${WORKDIR}/gh-outputs"
reset_gh() {
	printf '%s\n' "$@" >"${GH_OUTPUTS_FILE}"
	: >"${GH_LOG}"
}
scripted_gh() {
	printf '%s\n' "$*" >>"${GH_LOG}"
	local head
	head="$(head -n 1 "${GH_OUTPUTS_FILE}")"
	if (($(wc -l <"${GH_OUTPUTS_FILE}") > 1)); then
		tail -n +2 "${GH_OUTPUTS_FILE}" >"${GH_OUTPUTS_FILE}.next"
		mv "${GH_OUTPUTS_FILE}.next" "${GH_OUTPUTS_FILE}"
	fi
	[[ "${head}" == "EMPTY" ]] || printf '%s\n' "${head}"
}
# shellcheck disable=SC2329  # reached through retry_backoff in gh_retry
gh() { scripted_gh "$@"; }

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

# Pacing sleeps are stubbed out: every sleep in the tested paths is loop pacing,
# and the dispatch-timeout test otherwise takes 24 real seconds.
sleep() { :; }

echo "scripts/dogfood/validate-release-test.sh"

# --- a transient gh read is retried; the dispatch is not --------------------
#
# The gate polls `gh` for the whole of an hour-long billable window, so a single
# denial anywhere in it must not be terminal. The dispatch is the one call that
# is not a read: repeating it would start a second e2e run beside the first,
# which the last case here asserts.

GH_ATTEMPTS="${WORKDIR}/gh-attempts"
GH_FAILS="${WORKDIR}/gh-fails"
GH_FAIL_MATCH=""
GH_FLAKY_OUTPUT=""

# flaky_gh — a `gh` that denies its first N calls whose argv contains
# GH_FAIL_MATCH, then serves GH_FLAKY_OUTPUT. The counters live in files because
# every call site here runs gh inside a command substitution.
flaky_gh() {
	local n
	if [[ "$*" == *"${GH_FAIL_MATCH}"* ]]; then
		n=$(($(cat "${GH_ATTEMPTS}") + 1))
		echo "${n}" >"${GH_ATTEMPTS}"
		if ((n <= $(cat "${GH_FAILS}"))); then
			echo "gh: HTTP 401: Bad credentials (HTTP 401)" >&2
			return 1
		fi
	fi
	printf '%s\n' "${GH_FLAKY_OUTPUT}"
}

# arm_flaky MATCH FAILS OUTPUT — install flaky_gh with a denial budget.
arm_flaky() {
	GH_FAIL_MATCH="$1"
	echo 0 >"${GH_ATTEMPTS}"
	echo "$2" >"${GH_FAILS}"
	GH_FLAKY_OUTPUT="$3"
	# shellcheck disable=SC2329  # reached through retry_backoff in gh_retry
	gh() { flaky_gh "$@"; }
}

GH_RETRIES=5

# The measured shape: two denials, then the answer.
arm_flaky "run view" 2 "in_progress"
check "a transient gh denial is retried to an answer" "in_progress" \
	"$(gh_retry run view 999 --json status)"
check "  ...and it took the two retries" 3 "$(cat "${GH_ATTEMPTS}")"

# Bounded, so a real outage fails the gate rather than holding billable nodes
# on a schedule that never ends.
arm_flaky "run view" 99 ""
retry_rc=0
retry_err="$(gh_retry run view 999 2>&1)" || retry_rc=$?
check "a persistent denial still fails" 1 "${retry_rc}"
check "the retries are bounded at GH_RETRIES+1" 6 "$(cat "${GH_ATTEMPTS}")"
check_contains "an exhausted retry says how many it tried" "after 6 attempts" "${retry_err}"

# Each variable reaches the schedule. The runs above use the defaults, so they
# pass even if gh_retry stopped passing one through. 3 attempts gives two
# sleeps (default: six), a 20s base puts the first in [20, 30] (default 5), and
# a 20s cap holds the second there too (default 60 gives [40, 60]).
gh_sleeps=()
sleep() { gh_sleeps+=("$1"); }
arm_flaky "run view" 99 ""
GH_RETRIES=2 GH_RETRY_DELAY=20 GH_RETRY_MAX_DELAY=20 gh_retry run view 999 >/dev/null 2>&1 || true
sleep() { :; }
gh_wired=1
((${#gh_sleeps[@]} == 2)) || gh_wired=0
for i in 0 1; do
	[[ "${gh_sleeps[$i]:-}" =~ ^[0-9]+$ ]] && ((gh_sleeps[i] >= 20 && gh_sleeps[i] <= 30)) || gh_wired=0
done
check "GH_RETRIES, GH_RETRY_DELAY and GH_RETRY_MAX_DELAY reach the schedule" "1" "${gh_wired}"

# A gh that never returns is cut off and counted as a failed attempt. A subshell
# keeps this stub out of the cases below.
hung_rc=0
# shellcheck disable=SC2329  # reached through retry_backoff in gh_retry
hung_err="$(
	gh() { command -p sleep 30; }
	GH_ATTEMPT_TIMEOUT=1 GH_RETRIES=1 GH_RETRY_DELAY=0 gh_retry run view 999 2>&1
)" || hung_rc=$?
check "a hung gh call is cut off with 124" "124" "${hung_rc}"
check "a hung gh call reaches the retry" "2" "$(grep -c 'timed out after 1s' <<<"${hung_err}" || true)"

# The dispatch is NOT a read: denied, it must be attempted exactly once.
arm_flaky "workflow run" 99 "100"
dispatch_rc=0
dispatch_e2e_run >/dev/null 2>&1 || dispatch_rc=$?
check "a denied dispatch fails" 1 "${dispatch_rc}"
check "a dispatch is never retried" 1 "$(cat "${GH_ATTEMPTS}")"

# Restore the argv-logging stub the sections below script.
# shellcheck disable=SC2329  # reached through the sourced gate's functions
gh() { scripted_gh "$@"; }

# --- dispatch_e2e_run: the run-scoped routing that replaced the repo-wide flip ---

# The dispatched run is resolved from the URL `gh workflow run` prints. gh
# outputs: the dispatch's own output, and nothing else is asked. Not `$(...)`:
# E2E_RESOLVED_RUN_ID must land in THIS shell.
reset_gh "https://github.com/o/r/actions/runs/200"
E2E_RESOLVED_RUN_ID=""
if dispatch_e2e_run >"${WORKDIR}/out"; then
	echo "ok   a dispatched run resolves to the new run id"
else
	echo "FAIL a dispatched run whose URL is printed must resolve" >&2
	fails=$((fails + 1))
fi
check "the new dispatch run id is resolved" "200" "${E2E_RESOLVED_RUN_ID}"
# The load-bearing argument: without the runner input the matrix re-runs on
# GitHub-hosted runners and the gate validates nothing.
check_contains "the dispatch pins the runner input" 'runner="gag-ci-e2e"' "$(cat "${GH_LOG}")"
check_contains "the dispatch targets the workflow" "workflow run e2e-test.yml" "$(cat "${GH_LOG}")"
check_contains "the dispatch pins the ref" "--ref main" "$(cat "${GH_LOG}")"
# The run list lagged a dispatch by minutes on v1.9.0-rc.2's gate, twice, and
# both times its answer was an older run whose verdict the gate then reported.
if grep -q 'run list' "${GH_LOG}"; then
	echo "FAIL the dispatch must not consult the run list" >&2
	fails=$((fails + 1))
else
	echo "ok   the dispatch never consults the run list"
fi

# E2E_WORKFLOW selects the dispatched workflow (e.g. the e2e-calico.yml lane).
reset_gh "https://github.com/o/r/actions/runs/201"
E2E_WORKFLOW=e2e-calico.yml dispatch_e2e_run >/dev/null
check_contains "E2E_WORKFLOW selects the dispatched workflow" "workflow run e2e-calico.yml" "$(cat "${GH_LOG}")"

# A dispatch that prints no run URL must fail rather than guess a run.
reset_gh EMPTY
E2E_RESOLVED_RUN_ID=""
if err="$(dispatch_e2e_run 2>&1)"; then
	echo "FAIL a dispatch with no run URL must fail" >&2
	fails=$((fails + 1))
else
	echo "ok   a dispatch with no run URL fails instead of guessing a run"
	check_contains "  ...and says why" "printed no run URL" "${err}"
fi
check "  ...and resolves no run id" "" "${E2E_RESOLVED_RUN_ID}"

# A missing cosign binary fails the preflight — before anything billable.
if err="$(COSIGN="${WORKDIR}/no-such-cosign" preflight_cosign 2>&1)"; then
	echo "FAIL a missing cosign binary must fail the preflight" >&2
	fails=$((fails + 1))
else
	echo "ok   a missing cosign binary fails the preflight"
	check_contains "the cosign error says how to fix it" "make cosign" "${err}"
fi

# A present binary (via the COSIGN override) resolves into COSIGN_BIN.
printf '#!/bin/sh\n' >"${WORKDIR}/fake-cosign"
chmod +x "${WORKDIR}/fake-cosign"
COSIGN_BIN=""
COSIGN="${WORKDIR}/fake-cosign" preflight_cosign
check "COSIGN override resolves into COSIGN_BIN" "${WORKDIR}/fake-cosign" "${COSIGN_BIN}"

# A non-executable file is as unusable as a missing one (e.g. a partial download).
printf '' >"${WORKDIR}/noexec-cosign"
if COSIGN="${WORKDIR}/noexec-cosign" preflight_cosign 2>/dev/null; then
	echo "FAIL a non-executable cosign must fail the preflight" >&2
	fails=$((fails + 1))
else
	echo "ok   a non-executable cosign fails the preflight"
fi

# --- the e2e pool's CPU budget is reserved before CI can compete for it ------
#
# quota-test.sh owns the arithmetic; this owns the composition: which numbers
# feed it, that the cap is applied only when it binds, and that the ceiling is
# always put back. The lib readers are stubbed rather than gcloud, so a case is
# a set of live values rather than a gcloud format string. Why the gate
# reserves: docs/operations/release.md § "The gate reserves the e2e pool's CPU
# budget".

PROJECT=p ZONE=z CLUSTER=c
GCLOUD_LOG="${WORKDIR}/quota-gcloud.log"
gke_get_credentials_and_verify() { :; }

# The live values the stubbed readers below serve. Globals rather than closed-
# over locals: a bash function body is re-read at call time, so a `local` set
# while defining it is long gone by then.
FAKE_BUDGET=""
FAKE_USED=""
FAKE_SYSTEM_NODES=""
FAKE_WORKERS_MAX=""

global_cpu_budget() { echo "${FAKE_BUDGET} ${FAKE_USED}"; }
required_system_nodes() { echo "${FAKE_SYSTEM_NODES}"; }
pool_machine_type() {
	case "$1" in
		default-pool) echo "e2-standard-2" ;;
		e2e) echo "n2-standard-8" ;;
		workers) echo "e2-standard-4" ;;
	esac
}
# The normalized contract, space-separated, and nothing at all for a pool with
# autoscaling off. What this stub must not do is model gcloud: the real
# separator and its leading empty field are asserted against the live output in
# quota-test.sh, and a stub that sent a literal min here is what hid the parse.
pool_autoscaling() {
	case "$1" in
		e2e) echo "0 2" ;;
		workers) [[ -z "${FAKE_WORKERS_MAX}" ]] || echo "0 ${FAKE_WORKERS_MAX}" ;;
	esac
}
set_pool_autoscale_max() { echo "set $*" >>"${GCLOUD_LOG}"; }

# stub_quota BUDGET USED SYSTEM_NODES WORKERS_MAX — model the live cluster the
# preflight reads. Machine types are the real ones: e2-standard-2 system,
# n2-standard-8 e2e (max 2), e2-standard-4 workers.
stub_quota() {
	FAKE_BUDGET="$1"
	FAKE_USED="$2"
	FAKE_SYSTEM_NODES="$3"
	FAKE_WORKERS_MAX="$4"
	: >"${GCLOUD_LOG}"
	WORKERS_MAX_CAP=""
	WORKERS_MAX_RESTORE=""
}

# Today's live shape (measured 2026-08-12): a 64-vCPU limit, nothing in use, two
# always-on tenants. 64 - 4 system - 16 e2e = 44, which is 11 e2-standard-4
# nodes — more than the pool's configured 8, so nothing is capped. A gate that
# throttled CI here would be reserving capacity nobody is contending for.
stub_quota 64 0 2 8
quota_preflight >/dev/null
check "today's budget derives an 11-node ceiling" 11 "${WORKERS_MAX_CAP}"
reserve_cpu_budget >/dev/null
check "a ceiling that already fits is not touched" "" "$(cat "${GCLOUD_LOG}")"
check "an untouched ceiling leaves nothing to restore" "" "${WORKERS_MAX_RESTORE}"

# The rc.5 shape: the same cluster against the 32-vCPU limit that killed two
# runs. The reservation now binds — `workers` is held at 3 nodes so the e2e
# pool's 16 vCPU stays available.
stub_quota 32 0 2 8
quota_preflight >/dev/null
check "the old 32-vCPU limit derives a 3-node ceiling" 3 "${WORKERS_MAX_CAP}"
reserve_cpu_budget >/dev/null
check "a binding cap is applied to the workers pool" "set workers 0 3" "$(cat "${GCLOUD_LOG}")"
check "a binding cap records the ceiling to restore" "0 8" "${WORKERS_MAX_RESTORE}"

# ...and teardown puts it back. A ceiling left low outlives the gate and
# throttles everyone's CI.
: >"${GCLOUD_LOG}"
restore_cpu_budget >/dev/null
check "teardown restores the configured ceiling" "set workers 0 8" "$(cat "${GCLOUD_LOG}")"
check "a completed restore is not repeated" "" "${WORKERS_MAX_RESTORE}"

# A restore that cannot reach gcloud must not abort teardown before the lease is
# released — stranded billable nodes cost more than a throttled CI pool — but it
# must say so, and name the command that fixes it.
stub_quota 32 0 2 8
quota_preflight >/dev/null
reserve_cpu_budget >/dev/null
set_pool_autoscale_max() { return 1; }
restore_rc=0
restore_out="$(restore_cpu_budget 2>&1)" || restore_rc=$?
check "a failed restore does not fail teardown" 0 "${restore_rc}"
check_contains "a failed restore names the fix" "--max-nodes=8" "${restore_out}"
set_pool_autoscale_max() { echo "set $*" >>"${GCLOUD_LOG}"; }

# A third always-on tenant grows the system pool (lib/pool.sh derives one node
# per tenant AGC), which comes out of the same budget: 32 - 6 - 16 = 10, two
# worker nodes rather than three.
stub_quota 32 0 3 8
quota_preflight >/dev/null
check "a third tenant's system node comes out of the workers share" 2 "${WORKERS_MAX_CAP}"

# A benchmark pool left up after a campaign is the realistic way the budget
# shrinks under an otherwise unchanged gate: 4x e2-standard-4 workers-od is
# 16 vCPU of `used`, which the preflight reads live rather than predicting.
stub_quota 64 16 2 8
quota_preflight >/dev/null
check "capacity already in use is taken off the workers share" 7 "${WORKERS_MAX_CAP}"

# Nothing left for CI at all — the system and e2e pools consume the budget
# exactly. Fail here, where failure is free, rather than after the deploy. The
# remedy is to free capacity, not to raise the limit: a bigger number moves the
# collision rather than removing it.
stub_quota 20 0 2 8
preflight_rc=0
preflight_out="$(quota_preflight 2>&1)" || preflight_rc=$?
check "a budget that cannot cover both legs fails the preflight" 1 "${preflight_rc}"
check_contains "the failure names the quota" "CPUS_ALL_REGIONS" "${preflight_out}"
check_contains "the failure says to free capacity, not raise the limit" \
	"Free capacity before raising the limit" "${preflight_out}"

# An unreadable quota is not an unlimited one: the gate refuses rather than
# deploying blind on the constraint that starves it.
stub_quota 64 0 2 8
global_cpu_budget() { return 1; }
preflight_rc=0
preflight_out="$(quota_preflight 2>&1)" || preflight_rc=$?
check "an unreadable quota fails the preflight" 1 "${preflight_rc}"
check_contains "the unreadable-quota error says why it will not proceed" \
	"will not run blind" "${preflight_out}"
global_cpu_budget() { echo "${FAKE_BUDGET} ${FAKE_USED}"; }

# --- The sizing-profile leg: the gate must be able to FAIL on a dead profile ---
#
# The whole point of sizing_leg is that a profile which silently falls back to
# Static still provisions a healthy pod and still runs the matrix green, so
# every other leg reports success. These assertions pin that the leg can
# actually fail — a gate that cannot fail is decoration — and, just as
# importantly, that it does NOT fail on the one condition that is not a defect:
# Throughput's sample history not having matured yet.

# stub_sizing_kubectl installs a kubectl stub answering the three jsonpath reads
# sizing_leg makes: $1 = ci-e2e profile state, $2 = ci profile state,
# $3 = ci sample counts.
stub_sizing_kubectl() {
	local e2e_state="$1" ci_state="$2" ci_samples="$3"
	eval "kubectl() {
		case \"\$*\" in
			*runnerset\ ci-e2e*) printf '%s' '${e2e_state}' ;;
			*sizingRecommendation*) printf '%s' '${ci_samples}' ;;
			*runnerset\ ci\ *) printf '%s' '${ci_state}' ;;
		esac
	}"
}

# sizing_leg pins the cluster context before it reads anything, so the target
# vars must be set even though the stub ignores them (set -u).
PROJECT=p ZONE=z CLUSTER=c
gke_get_credentials_and_verify() { echo "pin"; }

# The happy path: NodeShare Active, the sampled worker matches the envelope.
stub_sizing_kubectl "Active" "Active" "31 27"
printf '%s' "${EXPECTED_NODESHARE_CPU}" >"${WORKDIR}/e2e-runner-cpu"
if out="$(sizing_leg 2>&1)"; then
	echo "ok   an actuating NodeShare passes the leg"
else
	echo "FAIL an actuating NodeShare must pass the leg" >&2
	fails=$((fails + 1))
fi
check_contains "the leg reports the derived request" "cpu request=${EXPECTED_NODESHARE_CPU}" "${out}"
check_contains "an active Throughput is reported as validated" "Throughput IS actuating" "${out}"

# A profile that fell back to Static is the exact failure this leg exists for.
stub_sizing_kubectl "AwaitingSamples" "Active" "31"
if out="$(sizing_leg 2>&1)"; then
	echo "FAIL a non-Active NodeShare must fail the gate" >&2
	fails=$((fails + 1))
else
	echo "ok   a non-Active NodeShare fails the gate"
fi
check_contains "the failure explains the fallback" "static values" "${out}"

# An empty state (no profile configured at all) must fail the same way — this is
# the pre-2026-07-26 condition, where the gate validated no profile whatsoever.
stub_sizing_kubectl "" "" ""
if sizing_leg >/dev/null 2>&1; then
	echo "FAIL an unconfigured NodeShare must fail the gate" >&2
	fails=$((fails + 1))
else
	echo "ok   an unconfigured NodeShare fails the gate"
fi

# Active but deriving the wrong number: the manifest envelope and this gate's
# expectation drifted apart.
stub_sizing_kubectl "Active" "Active" "31"
printf '%s' "999m" >"${WORKDIR}/e2e-runner-cpu"
if out="$(sizing_leg 2>&1)"; then
	echo "FAIL a mismatched derived request must fail the gate" >&2
	fails=$((fails + 1))
else
	echo "ok   a mismatched derived request fails the gate"
fi
check_contains "the mismatch names both values" "want '${EXPECTED_NODESHARE_CPU}'" "${out}"

# No worker sampled: the state assertion still holds, and the skip is announced
# rather than passing silently.
stub_sizing_kubectl "Active" "Active" "31"
rm -f "${WORKDIR}/e2e-runner-cpu"
if out="$(sizing_leg 2>&1)"; then
	echo "ok   an unsampled worker does not fail the leg"
else
	echo "FAIL an unsampled worker must not fail the leg" >&2
	fails=$((fails + 1))
fi
check_contains "the unsampled run announces the skip" "NOT checked" "${out}"

# Throughput below its sample threshold is NOT a release blocker — but it must
# be said out loud, because the profile then ships live-unvalidated.
stub_sizing_kubectl "Active" "AwaitingSamples" "4 6"
printf '%s' "${EXPECTED_NODESHARE_CPU}" >"${WORKDIR}/e2e-runner-cpu"
if out="$(sizing_leg 2>&1)"; then
	echo "ok   an immature Throughput history does not block the release"
else
	echo "FAIL an immature Throughput history must not block the release" >&2
	fails=$((fails + 1))
fi
check_contains "an unvalidated Throughput is called out" "NOT VALIDATED THIS RUN" "${out}"
check_contains "the sample counts are printed" "sampleCounts=[4 6]" "${out}"
# AwaitingSamples is the ONLY state whose cause is short history, so it is
# the only one allowed to say so — and it must not repeat the old advice to
# deploy spec.sizing ahead of the RC window, which sampling never depended on.
check_contains "an immature history names the sample shortfall" "short of ${MIN_SAMPLES_FOR_DRIFT} samples" "${out}"
check_contains "an immature history denies the soak requirement" "not a multi-day soak" "${out}"

# An EMPTY ci state is a different defect — spec.sizing never reached the
# cluster — and must not be reported as a sample shortfall. The distinction is
# load-bearing: start.sh cannot deploy a CR edit, so an operator sent to wait for
# samples would wait forever on a tenant that has no profile configured at all.
stub_sizing_kubectl "Active" "" ""
printf '%s' "${EXPECTED_NODESHARE_CPU}" >"${WORKDIR}/e2e-runner-cpu"
if out="$(sizing_leg 2>&1)"; then
	echo "ok   an undeployed Throughput does not block the release"
else
	echo "FAIL an undeployed Throughput must not block the release" >&2
	fails=$((fails + 1))
fi
check_contains "an undeployed Throughput is called out" "NOT VALIDATED THIS RUN" "${out}"
check_contains "an undeployed Throughput names the deploy gap" "spec.sizing is not on the live" "${out}"
check_contains "an undeployed Throughput names start.sh as unable to apply" "never applies CRs" "${out}"
if [[ "${out}" == *"short of ${MIN_SAMPLES_FOR_DRIFT} samples"* ]]; then
	echo "FAIL an undeployed Throughput must not be blamed on sample history" >&2
	fails=$((fails + 1))
else
	echo "ok   an undeployed Throughput is not blamed on sample history"
fi

# --- failure diagnostics are captured before teardown evicts them ---

# Stub the cluster touchpoints. kubectl records its argv (proving which
# snapshots run) and prints nothing, so the unhealthy-pod describe loop has no
# lines to read.
PROJECT=p ZONE=z CLUSTER=c
KUBECTL_LOG="${WORKDIR}/kubectl.log"
gke_get_credentials_and_verify() { echo "pin $1/$2/$3"; }
kubectl() { echo "kubectl $*" >>"${KUBECTL_LOG}"; }

: >"${KUBECTL_LOG}"
out="$(dump_diagnostics)"
check_contains "diagnostics snapshot the nodes" "get nodes" "$(cat "${KUBECTL_LOG}")"
check_contains "diagnostics snapshot the pods" "get pods -A -o wide" "$(cat "${KUBECTL_LOG}")"
check_contains "diagnostics snapshot the events" "get events" "$(cat "${KUBECTL_LOG}")"

# A failed context pin skips the snapshot without failing — teardown follows.
gke_get_credentials_and_verify() { return 1; }
: >"${KUBECTL_LOG}"
if out="$(dump_diagnostics 2>&1)"; then
	echo "ok   a failed context pin does not fail the dump"
else
	echo "FAIL a failed context pin must not fail the dump" >&2
	fails=$((fails + 1))
fi
check_contains "a failed pin announces the skip" "skipping the snapshot" "${out}"
check "a failed pin runs no kubectl" "" "$(cat "${KUBECTL_LOG}")"

# teardown dumps diagnostics only on failure, and BEFORE the stop scripts run.
# The stop scripts are stubbed via SCRIPT_DIR; WORKDIR is cleared inside the
# subshell so teardown's cleanup cannot delete this test's own workdir.
STUB_DIR="${WORKDIR}/stubs"
mkdir -p "${STUB_DIR}"
printf 'echo "stub e2e-stop"\n' >"${STUB_DIR}/e2e-stop.sh"
printf 'echo "stub stop"\n' >"${STUB_DIR}/stop.sh"
gke_get_credentials_and_verify() { echo "pin"; }

out="$(
	set +e
	SCRIPT_DIR="${STUB_DIR}" WORKDIR=""
	(exit 3)
	teardown 2>&1
)"
check_contains "a failed gate dumps diagnostics" "Failure diagnostics" "${out}"
check_contains "diagnostics run before the stop scripts" "Failure diagnostics" "${out%%stub e2e-stop*}"
check_contains "teardown still stops after the dump" "stub stop" "${out}"
check_contains "teardown reports the gate's exit code" "(exit 3)" "${out}"

out="$(
	set +e
	SCRIPT_DIR="${STUB_DIR}" WORKDIR=""
	(exit 0)
	teardown 2>&1
)"
if [[ "${out}" == *"Failure diagnostics"* ]]; then
	echo "FAIL a green gate must not dump diagnostics" >&2
	fails=$((fails + 1))
else
	echo "ok   a green gate does not dump diagnostics"
fi
check_contains "a green teardown still stops" "stub stop" "${out}"

# --- an orphaned run is reclaimed; nothing else is --------------------------
#
# The killed-gate state is a lease for this target whose owning process is gone.
# The stop scripts are stubbed through SCRIPT_DIR and log to a file (they run as
# child processes), so these assert both that the reclaim tears down and — the
# direction that would cost somebody their cluster — that it does not.

PROJECT=p ZONE=z CLUSTER=c
STOP_LOG="${SCRATCH}/stop.log"
LEASE_FILE="$(lease_fake_path "${PROJECT}" "${ZONE}" "${CLUSTER}")"
export STOP_LOG LEASE_FILE
cat >"${STUB_DIR}/e2e-stop.sh" <<'STUB'
printf 'e2e-stop\n' >>"${STOP_LOG}"
exit "${RECLAIM_E2E_STOP_RC:-0}"
STUB
# The stop stub records whether the lease was still there while it ran, which is
# what makes "released last" observable instead of read off the source.
cat >"${STUB_DIR}/stop.sh" <<'STUB'
if [[ -f "${LEASE_FILE}" ]]; then
	printf 'stop lease=held\n' >>"${STOP_LOG}"
else
	printf 'stop lease=released\n' >>"${STOP_LOG}"
fi
exit "${RECLAIM_STOP_RC:-0}"
STUB
SCRIPT_DIR="${STUB_DIR}"

# The gate's own pid is what a real acquire records, so a stub decides whether
# that pid still looks like a running gate.
GATE_CMD="bash scripts/dogfood/validate-release.sh v1.3.0-rc.4"
lease_process_command() { [[ "$1" == "$$" ]] && echo "${OWNER_ALIVE:+${GATE_CMD}}"; }

# arm_lease STATE — put the target's lease into STATE and clear the call log.
arm_lease() {
	rm -rf "${RELEASE_LEASE_DIR}"
	: >"${STOP_LOG}"
	case "$1" in
	free) OWNER_ALIVE="" ;;
	held)
		OWNER_ALIVE=1
		lease_acquire "${PROJECT}" "${ZONE}" "${CLUSTER}" v1.3.0-rc.4
		;;
	orphaned)
		OWNER_ALIVE=1
		lease_acquire "${PROJECT}" "${ZONE}" "${CLUSTER}" v1.3.0-rc.4
		OWNER_ALIVE=""
		;;
	esac
}

run_reclaim() {
	set +e
	reclaim_orphaned_gate >"${SCRATCH}/reclaim.out" 2>&1
	RECLAIM_RC=$?
	set -e
	RECLAIM_OUT="$(cat "${SCRATCH}/reclaim.out")"
}

# A target no lease claims is the case that must cost nothing: an operator who
# scaled the cluster up by hand leaves exactly this state, and a mechanism that
# read nodes-are-up as an orphan would delete their environment.
arm_lease free
run_reclaim
check "an unclaimed target reclaims nothing" 0 "${RECLAIM_RC}"
check "an unclaimed target runs no teardown" "" "$(cat "${STOP_LOG}")"

# The killed-gate state itself.
arm_lease orphaned
run_reclaim
check "an orphaned gate's cluster is torn back down" 0 "${RECLAIM_RC}"
check "the reclaim runs both stop scripts, e2e first" \
	"e2e-stop
stop lease=held" "$(cat "${STOP_LOG}")"
check_contains "the reclaim says what it found" "did not finish tearing down" "${RECLAIM_OUT}"
check "a completed reclaim frees the target" "free" \
	"$(lease_state "${PROJECT}" "${ZONE}" "${CLUSTER}")"

# A gate that is still running owns its cluster. Reclaiming here would delete
# the environment out from under it — strictly worse than the leak.
arm_lease held
run_reclaim
check "a live gate's cluster is not reclaimed" 1 "${RECLAIM_RC}"
check "a live gate's cluster sees no teardown" "" "$(cat "${STOP_LOG}")"
check_contains "the refusal names the other gate" "already owns" "${RECLAIM_OUT}"
check "a refused reclaim leaves the live lease alone" "held" \
	"$(lease_state "${PROJECT}" "${ZONE}" "${CLUSTER}")"

# remote_lease RENEWED_AGO — another host's record, renewed that long ago.
remote_lease() {
	local t=$(($(date +%s) - $1)) iso
	iso="$(date -u -r "${t}" +%Y-%m-%dT%H:%M:%S.000000Z 2>/dev/null ||
		date -u -d "@${t}" +%Y-%m-%dT%H:%M:%S.000000Z)"
	lease_fake_write "${PROJECT}" "${ZONE}" "${CLUSTER}" ci-runner-7/4242 "${iso}" 600 "${iso}" v9.9.9-rc.1
}

# A gate on another host renewing its lease owns the cluster as surely as one
# here does: the case a shared lease exists for, a CI run and a local one at once.
arm_lease free
remote_lease 30
run_reclaim
check "another host's live lease is not reclaimed" 1 "${RECLAIM_RC}"
check "another host's live lease sees no teardown" "" "$(cat "${STOP_LOG}")"
check_contains "the refusal names the other host's gate" "ci-runner-7/4242" "${RECLAIM_OUT}"

# A runner lost before its own reclaim step ran stops renewing; once the lease
# lapses, any host reclaims it, and holds it while the stop scripts drain.
arm_lease free
remote_lease 3600
run_reclaim
check "a vanished runner's lapsed lease is reclaimed" 0 "${RECLAIM_RC}"
check "the reclaim holds the lease while the stop scripts run" \
	"e2e-stop
stop lease=held" "$(cat "${STOP_LOG}")"
check "a reclaimed runner's lease is released" "free" \
	"$(lease_state "${PROJECT}" "${ZONE}" "${CLUSTER}")"

# A record that names no host/pid holder cannot be judged at all, so it is
# reported, never acted on.
arm_lease free
lease_fake_write "${PROJECT}" "${ZONE}" "${CLUSTER}" kube-controller-manager "" 600 "" ""
run_reclaim
check "an unattributable lease is not reclaimed" 1 "${RECLAIM_RC}"
check "an unattributable lease sees no teardown" "" "$(cat "${STOP_LOG}")"
check_contains "the refusal explains why it cannot judge" "cannot judge" "${RECLAIM_OUT}"

# An unreadable lease is not a free one: with bad credentials it may hide a live
# gate, and a reclaim that read it as free would carry on to scale up over it.
arm_lease orphaned
LEASE_FAKE_READ_FAILS=1
run_reclaim
unset LEASE_FAKE_READ_FAILS
check "an unreadable lease fails the gate" 1 "${RECLAIM_RC}"
check "an unreadable lease sees no teardown" "" "$(cat "${STOP_LOG}")"
check_contains "the refusal says an unreadable lease is not free" "not a free one" "${RECLAIM_OUT}"

# A reclaim that could not finish must keep the record. Discarding it would
# leave the nodes up with nothing left that knows they are orphaned — the
# original bug, re-created by the fix.
arm_lease orphaned
RECLAIM_STOP_RC=1
export RECLAIM_STOP_RC
run_reclaim
unset RECLAIM_STOP_RC
check "a failed reclaim fails the gate" 1 "${RECLAIM_RC}"
check "a failed reclaim keeps the lease for the next attempt" "orphaned" \
	"$(lease_state "${PROJECT}" "${ZONE}" "${CLUSTER}")"
check_contains "the failure says the lease is kept" "next run retries" "${RECLAIM_OUT}"

# --- teardown releases the lease, and only its own ---------------------------

# Released last, after the stop scripts: a teardown killed mid-drain must still
# read as orphaned to the next run.
arm_lease held
(
	set +e
	WORKDIR=""
	teardown
) >/dev/null 2>&1
check "a completed teardown releases its own lease" "free" \
	"$(lease_state "${PROJECT}" "${ZONE}" "${CLUSTER}")"
check "the lease is still held while the stop scripts run" \
	"stop lease=held" "$(grep -F 'stop lease' "${STOP_LOG}")"

# A stop script that refuses and returns leaves nodes up exactly as a kill
# mid-drain does, so the lease must outlive it: --reclaim keys on nothing else,
# and dropping it reported "nothing to reclaim" while three instances
# billed. Each stop script is failed on its own, since either refusal strands.
for failing in RECLAIM_E2E_STOP_RC RECLAIM_STOP_RC; do
	script="stop.sh"
	[[ "${failing}" == RECLAIM_E2E_STOP_RC ]] && script="e2e-stop.sh"
	arm_lease held
	out="$(
		set +e
		WORKDIR=""
		export "${failing}=1"
		teardown 2>&1
	)" || true # a pass with a refused stop exits 1; gate_exit below asserts it
	check "a teardown whose ${script} fails keeps its lease" "held" \
		"$(lease_state "${PROJECT}" "${ZONE}" "${CLUSTER}")"
	check_contains "a teardown whose ${script} fails says the lease is kept" \
		"Teardown INCOMPLETE" "${out}"
	check_contains "a teardown whose ${script} fails names --reclaim" "--reclaim" "${out}"
	if [[ "${out}" == *"Teardown complete"* ]]; then
		echo "FAIL a teardown whose ${script} fails must not report complete" >&2
		fails=$((fails + 1))
	else
		echo "ok   a teardown whose ${script} fails does not report complete"
	fi
done

# Once the gate process exits, that kept lease reads as orphaned, which is the
# state --reclaim acts on.
OWNER_ALIVE=""
check "a kept lease is reclaimable once the gate exits" "orphaned" \
	"$(lease_state "${PROJECT}" "${ZONE}" "${CLUSTER}")"

# --- a pass whose teardown left nodes up does not exit 0 --------------------
#
# The status is the gate's process status after its EXIT trap, which only a child
# bash can observe: calling teardown in a subshell never fires the trap, and a
# trap that returns keeps the script's status (measured on bash 5.3.15).

# gate_exit GATE_RC — the exit status of a child gate that ends with GATE_RC and
# tears down through the real EXIT trap. The failed-pin stub keeps the failure
# diagnostics off the network. REPO is required: main() sets it before arming the
# trap, and without it set -u kills the trap and every case reads 1.
gate_exit() {
	local rc=0
	REPO="${REPO}" PROJECT="${PROJECT}" ZONE="${ZONE}" CLUSTER="${CLUSTER}" bash -c '
		source "$1"
		source "$4"
		SCRIPT_DIR="$2" WORKDIR=""
		gke_get_credentials_and_verify() { return 1; }
		trap teardown EXIT
		exit "$3"
	' gate "${REPO_ROOT}/scripts/dogfood/validate-release.sh" "${STUB_DIR}" "$1" \
		"${REPO_ROOT}/scripts/dogfood/lib/lease-fake.sh" >/dev/null 2>&1 || rc=$?
	echo "${rc}"
}

arm_lease free
check "a pass with a complete teardown exits 0" 0 "$(gate_exit 0)"
for failing in RECLAIM_E2E_STOP_RC RECLAIM_STOP_RC; do
	script="stop.sh"
	[[ "${failing}" == RECLAIM_E2E_STOP_RC ]] && script="e2e-stop.sh"
	export "${failing}=1"
	# Each run starts free: a refused stop keeps the lease the teardown re-took,
	# and the next child would read that as another holder's.
	arm_lease free
	check "a pass whose ${script} refuses exits 1" 1 "$(gate_exit 0)"
	arm_lease free
	check "a failure whose ${script} refuses keeps its own status" 3 "$(gate_exit 3)"
	unset "${failing}"
done

# A gate whose renewals lapsed can find another holder on its lease: a host
# reclaimed it and may be running its own gate. That teardown must leave the
# cluster alone and the successor's lease intact, and must not exit 0.
arm_lease free
remote_lease 30
out="$(
	set +e
	WORKDIR=""
	(exit 0)
	teardown 2>&1
)" && teardown_rc=0 || teardown_rc=$?
check "a teardown whose lease another holder took exits 1" 1 "${teardown_rc}"
check "a teardown whose lease another holder took runs no stop script" "" "$(cat "${STOP_LOG}")"
check_contains "the skipped teardown says why" "Teardown SKIPPED" "${out}"
check "a teardown never releases another holder's lease" "held" \
	"$(lease_state "${PROJECT}" "${ZONE}" "${CLUSTER}")"

# A reclaimer that tore this run's cluster down released the lease, and its own
# gate may be about to acquire one. Teardown re-takes the lease before running
# anything, so it runs on the record (and that gate refuses) or not at all.
arm_lease held
rm -f "${LEASE_FILE}"
(
	set +e
	WORKDIR=""
	teardown
) >/dev/null 2>&1
check "a teardown whose lease was deleted re-takes it before the stop scripts" \
	"e2e-stop
stop lease=held" "$(cat "${STOP_LOG}")"
check "the re-taken lease is released after the teardown" "free" \
	"$(lease_state "${PROJECT}" "${ZONE}" "${CLUSTER}")"

# The successor got there first: the re-take fails and another holder is now on
# record, so this teardown is the one that must leave the cluster alone.
arm_lease held
rm -f "${LEASE_FILE}"
out="$(
	set +e
	WORKDIR=""
	lease_api_create() {
		remote_lease 1
		return 1
	}
	teardown 2>&1
)" && teardown_rc=0 || teardown_rc=$?
check "a teardown that loses the re-take to a successor exits 1" 1 "${teardown_rc}"
check "a teardown that loses the re-take runs no stop script" "" "$(cat "${STOP_LOG}")"
check "a teardown that loses the re-take leaves the successor's lease" "held" \
	"$(lease_state "${PROJECT}" "${ZONE}" "${CLUSTER}")"

# A re-take refused by the API with no other holder on record is no evidence of
# a successor, so the nodes this run scaled up still come down.
arm_lease held
rm -f "${LEASE_FILE}"
LEASE_FAKE_WRITE_FAILS=1
(
	set +e
	WORKDIR=""
	teardown
) >/dev/null 2>&1
unset LEASE_FAKE_WRITE_FAILS
check "a teardown whose re-take the API refuses still stops the cluster" \
	"e2e-stop
stop lease=released" "$(cat "${STOP_LOG}")"

# An unreadable lease is not evidence of a successor, so teardown still stops
# this run's nodes: stranding them is the leak the lease exists to end.
arm_lease held
LEASE_FAKE_READ_FAILS=1
(
	set +e
	WORKDIR=""
	teardown
) >/dev/null 2>&1
unset LEASE_FAKE_READ_FAILS
check "a teardown that cannot read its lease still stops the cluster" \
	"e2e-stop
stop lease=held" "$(cat "${STOP_LOG}")"

# --- progress_reset_unless_held: a spent stream must not outlive its run ---
#
# The gate writes no event until after preflight, so until the stream is emptied
# every reader renders whatever the last run left.
#
# The teardown block above narrowed lease_process_command to one foreign pid, so
# restore the liveness stub these cases need: without it `held` arms an orphan
# and the state under test never occurs. Each case asserts the lease state it
# claims rather than trusting arm_lease.
lease_process_command() { [[ "$1" == "$$" ]] && echo "${OWNER_ALIVE:+${GATE_CMD}}"; }

STALE_STREAM="${SCRATCH}/stale-progress.jsonl"
seed_spent_stream() {
	cat >"${STALE_STREAM}" <<'STREAM'
{"kind":"phase","t":1786326912,"phase":"gate","state":"start","detail":"v1.4.0-rc.2"}
{"kind":"phase","t":1786334974,"phase":"gate","state":"done","detail":"validation PASSED for v1.4.0-rc.2"}
STREAM
}

reset_with_lease() {
	arm_lease "$1"
	seed_spent_stream
	RELEASE_PROGRESS_FILE="${STALE_STREAM}" RELEASE_STATUS_FILE="" progress_reset_unless_held
}

reset_with_lease free
check "the free case really is free" "free" \
	"$(lease_state "${PROJECT}" "${ZONE}" "${CLUSTER}")"
check "a spent stream is emptied before preflight" "" "$(cat "${STALE_STREAM}")"
check "an emptied stream renders preflight, not the last verdict" "preflight" \
	"$(progress_status_json "${STALE_STREAM}" | jq -r .gate)"
check "an emptied stream carries no RC" "null" \
	"$(progress_status_json "${STALE_STREAM}" | jq -r '.rc // "null"')"

# The one state that must not be cleared: that stream belongs to the gate that
# is still writing it, and lease_acquire refuses this run moments later.
reset_with_lease held
check "the held case really is held" "held" \
	"$(lease_state "${PROJECT}" "${ZONE}" "${CLUSTER}")"
check_contains "a live gate's stream is left alone" "v1.4.0-rc.2" "$(cat "${STALE_STREAM}")"

# A killed gate has no live owner, so its stream is spent like any other.
reset_with_lease orphaned
check "the orphaned case really is orphaned" "orphaned" \
	"$(lease_state "${PROJECT}" "${ZONE}" "${CLUSTER}")"
check "an orphaned gate's stream is emptied" "" "$(cat "${STALE_STREAM}")"

# An unreadable lease cannot rule a live owner out, so its stream is left too.
arm_lease held
seed_spent_stream
LEASE_FAKE_READ_FAILS=1
RELEASE_PROGRESS_FILE="${STALE_STREAM}" RELEASE_STATUS_FILE="" progress_reset_unless_held
unset LEASE_FAKE_READ_FAILS
check_contains "an unreadable lease's stream is left alone" "v1.4.0-rc.2" "$(cat "${STALE_STREAM}")"

# --- capacity_leg: the admission ladder is evaluated, and its quota rung binds ---
#
# The leg MUTATES the live tenant (it tightens the ResourceQuota to zero
# headroom), so both directions are asserted: that the constrained path is
# really entered, and that the ceiling is put back on every exit, the failure
# exits included. Withholding is DERIVED from the modelled ceiling rather than
# scripted: the stub recomputes headroom from whatever the leg last patched, so
# a test cannot assert a bind that the patch never caused.

# capacity_leg is run IN THIS SHELL, output redirected to a file, rather than
# captured through $(...). Command substitution forks a subshell, which swallows
# every global the leg sets (the stub's ceiling, and E2E_QUOTA_RESTORE, which
# main()'s teardown reads), and assertions on those then pass for any
# implementation.
#
# The stub's own state stays in files regardless: cheap, and it keeps the model
# inspectable between cases.
CAP_HARD_FILE="${SCRATCH}/cap-hard"     # the tenant's pods ceiling, as patched
CAP_PATCHES_FILE="${SCRATCH}/cap-patch" # how many patches the leg has issued
CAP_OUT="${SCRATCH}/cap-out"            # the leg's own output, per case

CAP_USED="2"       # pods already counted against the quota (headroom = hard - used)
CAP_ADVERTISED="2" # X-ScaleSetMaxCapacity when nothing withholds
CAP_RUNGS="quota capacity scaleup"
CAP_QUOTA_BINDS=1   # 0 => the rung is evaluated but never binds
CAP_QUOTA_LATCHES=0 # 1 => it keeps withholding after the headroom returns

# The placeability rung's own verdict, published as the WorkerCapacityDeclined
# condition. An EMPTY reason models the condition being absent, which is what mode
# Off does — the set did not opt in — and is deliberately distinct from a False
# condition carrying CapacityAvailable, which is the opt-in's evidence.
CAP_GATE_STATUS="False"
CAP_GATE_REASON="CapacityAvailable"
CAP_GATE_MESSAGE="the cluster can place this runner set's worker pods; job intake is not gated"

# cap_reset — put the modelled tenant back to its manifest shape and zero the
# patch counter. Called before each case so one case cannot inherit another's.
cap_reset() {
	printf '6' >"${CAP_HARD_FILE}"
	printf '0' >"${CAP_PATCHES_FILE}"
	CAPACITY_DRIVEN=""
	CAP_GATE_STATUS="False"
	CAP_GATE_REASON="CapacityAvailable"
	CAP_GATE_MESSAGE="the cluster can place this runner set's worker pods; job intake is not gated"
	# Cleared here too, or "a declined drive leaves nothing to undo" can only
	# redden off a leak from the happy path above it. Isolated, it asserts what
	# it names: the declined path returns before anything sets the flag, so
	# moving that assignment above the baseline guard is caught.
	E2E_QUOTA_RESTORE=""
}

cap_hard() { cat "${CAP_HARD_FILE}"; }
cap_patches() { cat "${CAP_PATCHES_FILE}"; }

capacity_model_withheld() {
	local rung slots headroom
	headroom=$(($(cap_hard) - CAP_USED))
	((headroom >= 0)) || headroom=0
	for rung in ${CAP_RUNGS}; do
		slots=0
		if [[ "${rung}" == "quota" ]]; then
			# A latch only engages once the rung has actually bound, which is what
			# separates it from a tenant that was already at its ceiling. Modelling
			# it as "always withholding" would instead reproduce a dirty baseline,
			# and the leg declines to drive from one — so the latch case would pass
			# for the wrong reason and assert nothing about releasing.
			if ((CAP_QUOTA_LATCHES)) && (($(cap_patches) > 0)); then
				slots="${CAP_ADVERTISED}"
			elif ((CAP_QUOTA_BINDS)) && ((headroom == 0)); then
				slots="${CAP_ADVERTISED}"
			fi
		fi
		printf '%s=%s\n' "${rung}" "${slots}"
	done
}

kubectl() {
	case "$*" in
	*patch*resourcequota*)
		printf '%s' "$*" | awk -F'"pods":"' '{print $2}' | awk -F'"' '{print $1}' \
			>"${CAP_HARD_FILE}"
		printf '%s' "$(($(cap_patches) + 1))" >"${CAP_PATCHES_FILE}"
		;;
	*resourcequota*status.used.pods*) printf '%s' "${CAP_USED}" ;;
	*resourcequota*status.hard.pods*) cap_hard ;;
	*advertisedCapacity*) printf '%s' "${CAP_ADVERTISED}" ;;
	*withheldCapacity*) capacity_model_withheld ;;
	*WorkerCapacityDeclined*.status\}*) printf '%s' "${CAP_GATE_STATUS}" ;;
	*WorkerCapacityDeclined*.reason\}*) printf '%s' "${CAP_GATE_REASON}" ;;
	*WorkerCapacityDeclined*.message\}*) printf '%s' "${CAP_GATE_MESSAGE}" ;;
	esac
}

# Short enough that the two timeout cases below cost three stubbed iterations
# rather than five real minutes.
CAPACITY_POLL_TIMEOUT=3
E2E_QUOTA_RESTORE=""
cap_reset

# The happy path: every rung evaluated, the rung binds at zero headroom, and it
# releases once the ceiling goes back.
rc=0
capacity_leg >"${CAP_OUT}" 2>&1 || rc=$?
die_if_killed "an evaluated, binding, releasing quota rung" "$rc"
out="$(cat "${CAP_OUT}")"
if ((rc == 0)); then
	echo "ok   an evaluated, binding, releasing quota rung passes the leg"
else
	echo "FAIL an evaluated, binding, releasing quota rung must pass the leg" >&2
	fails=$((fails + 1))
fi
check_contains "the leg reports the advertisement" "advertisedCapacity=2" "${out}"
check_contains "the leg reports the bind" "bound at zero headroom" "${out}"
check_contains "the leg reports the release" "released after the quota was restored" "${out}"
check "the happy path puts the ceiling back" "6" "$(cap_hard)"
check "the happy path leaves nothing to undo" "" "${E2E_QUOTA_RESTORE}"
# The half it cannot drive must still be named, not silently skipped: a leg that
# reported only what it proved would read as having covered the whole ladder.
# The rung's verdict IS now asserted (see capacity_gate_verdict below); its
# negative verdict is what remains undriven, and the two must not be conflated.
check_contains "the undriven negative verdict is called out" "stays undriven" "${out}"
# A driven pass and a declined pass are both exit 0, so the phase event alone
# cannot separate them — the detail is what a release-sentinel.sh reader gets.
check_contains "a driven rung is recorded for the progress stream" "quota rung driven" "${CAPACITY_DRIVEN}"

# A tenant already at its quota ceiling withholds before the leg touches anything.
# Driving from there would assert a bind this leg did not cause, and the release
# could never return to zero, which the leg would report as a latch — a false
# alarm about the product. It must decline to drive, and say so.
cap_reset
printf '2' >"${CAP_HARD_FILE}" # == CAP_USED, so headroom is already zero
rc=0
capacity_leg >"${CAP_OUT}" 2>&1 || rc=$?
die_if_killed "an already-constrained tenant" "$rc"
out="$(cat "${CAP_OUT}")"
if ((rc == 0)); then
	echo "ok   an already-constrained tenant does not fail the leg"
else
	echo "FAIL an already-constrained tenant must not fail the leg" >&2
	fails=$((fails + 1))
fi
check_contains "the leg declines to drive from a dirty baseline" "already withholding" "${out}"
check_contains "the declined drive names the remedy" "raise the quota" "${out}"
check "a declined drive tightens nothing" "0" "$(cap_patches)"
check "a declined drive leaves nothing to undo" "" "${E2E_QUOTA_RESTORE}"
check_contains "a declined drive says so in the progress stream" "NOT driven" "${CAPACITY_DRIVEN}"

# A rung missing from withheldCapacity is the regression this leg exists for —
# an absent reason means the rung was never evaluated on this tier, which
# is a different statement from it not binding.
CAP_RUNGS="capacity scaleup"
cap_reset
rc=0
capacity_leg >"${CAP_OUT}" 2>&1 || rc=$?
die_if_killed "an unevaluated quota rung" "$rc"
out="$(cat "${CAP_OUT}")"
if ((rc == 0)); then
	echo "FAIL an unevaluated quota rung must fail the gate" >&2
	fails=$((fails + 1))
else
	echo "ok   an unevaluated quota rung fails the gate"
fi
check_contains "the failure names the absent rung" "withheldCapacity: quota" "${out}"
check_contains "the failure distinguishes absent from zero" "explicit zero" "${out}"
# It fails BEFORE tightening anything: the ladder is not evaluated, so driving it
# would prove nothing and would spend a mutation to learn it.
check "an unevaluated rung tightens nothing" "0" "$(cap_patches)"
CAP_RUNGS="quota capacity scaleup"

# No advertisement at all: the listener never polled, or the set is not on the
# scale-set tier — either way the ladder never ran.
CAP_ADVERTISED=""
cap_reset
rc=0
capacity_leg >"${CAP_OUT}" 2>&1 || rc=$?
die_if_killed "an unpublished advertisedCapacity" "$rc"
out="$(cat "${CAP_OUT}")"
if ((rc == 0)); then
	echo "FAIL an unpublished advertisedCapacity must fail the gate" >&2
	fails=$((fails + 1))
else
	echo "ok   an unpublished advertisedCapacity fails the gate"
fi
check_contains "the failure names the empty advertisement" "no advertisedCapacity" "${out}"
CAP_ADVERTISED="2"

# Evaluated but not binding at zero headroom: the tenant would keep claiming jobs
# whose pods the quota cannot admit. The gate must fail AND must still restore.
CAP_QUOTA_BINDS=0
cap_reset
rc=0
capacity_leg >"${CAP_OUT}" 2>&1 || rc=$?
die_if_killed "a non-binding quota rung" "$rc"
out="$(cat "${CAP_OUT}")"
if ((rc == 0)); then
	echo "FAIL a non-binding quota rung must fail the gate" >&2
	fails=$((fails + 1))
else
	echo "ok   a non-binding quota rung fails the gate"
fi
check_contains "the failure names the claim-and-stall it allows" "claim-and-stall" "${out}"
check "a non-binding rung still restores the ceiling" "6" "$(cap_hard)"
CAP_QUOTA_BINDS=1

# Latched: the rung keeps withholding after the ceiling is restored. The
# advertisement is a per-poll read rather than a latch, so this would throttle a
# tenant indefinitely on a quota that has already been raised.
CAP_QUOTA_LATCHES=1
cap_reset
rc=0
capacity_leg >"${CAP_OUT}" 2>&1 || rc=$?
die_if_killed "a latched quota rung" "$rc"
out="$(cat "${CAP_OUT}")"
if ((rc == 0)); then
	echo "FAIL a latched quota rung must fail the gate" >&2
	fails=$((fails + 1))
else
	echo "ok   a latched quota rung fails the gate"
fi
check_contains "the failure says the rung is not a latch" "per-poll read, not" "${out}"
check "a latched rung still restores the ceiling" "6" "$(cap_hard)"
CAP_QUOTA_LATCHES=0

# --- capacity_gate_verdict: the placeability rung published a real verdict ---
#
# The rung's withheldCapacity zero, asserted above, says the ladder ran; it does
# not say the set opted in, because that zero is written either way. These cover
# the condition that does say it, in both directions: the two shapes that mean
# the opt-in is not in force must fail the gate, and the two real verdicts must
# not — a decline least of all, since it is the verdict the leg cannot drive.

# Absent: mode Off removes the condition rather than publishing it False, so an
# empty reason is "did not opt in" and not "opted in and found capacity".
cap_reset
CAP_GATE_STATUS=""
CAP_GATE_REASON=""
CAP_GATE_MESSAGE=""
rc=0
capacity_leg >"${CAP_OUT}" 2>&1 || rc=$?
die_if_killed "an absent WorkerCapacityDeclined condition" "$rc"
out="$(cat "${CAP_OUT}")"
if ((rc == 0)); then
	echo "FAIL an absent WorkerCapacityDeclined condition must fail the gate" >&2
	fails=$((fails + 1))
else
	echo "ok   an absent WorkerCapacityDeclined condition fails the gate"
fi
check_contains "the failure says absent is not False" "ABSENT, not False" "${out}"
check "an unopted-in set still restores the ceiling" "6" "$(cap_hard)"

# Unsupported: the CRD accepted the field but this AGC does not implement the
# mode, so the gate fails open and the rung ships unproven for the release.
cap_reset
CAP_GATE_REASON="GateModeUnsupported"
rc=0
capacity_leg >"${CAP_OUT}" 2>&1 || rc=$?
die_if_killed GateModeUnsupported "$rc"
out="$(cat "${CAP_OUT}")"
if ((rc == 0)); then
	echo "FAIL GateModeUnsupported must fail the gate" >&2
	fails=$((fails + 1))
else
	echo "ok   GateModeUnsupported fails the gate"
fi
check_contains "the failure points at the AGC image, not the CRD" \
	"AGC older than the CRD" "${out}"

# The happy verdict: opted in, evaluated, capacity available.
cap_reset
rc=0
capacity_leg >"${CAP_OUT}" 2>&1 || rc=$?
die_if_killed "a published CapacityAvailable verdict" "$rc"
out="$(cat "${CAP_OUT}")"
if ((rc == 0)); then
	echo "ok   a published CapacityAvailable verdict passes the leg"
else
	echo "FAIL a published CapacityAvailable verdict must pass the leg" >&2
	fails=$((fails + 1))
fi
check_contains "the leg reports the verdict" "reason=CapacityAvailable" "${out}"
check_contains "the leg still says the negative verdict is undriven" \
	"stays undriven" "${out}"

# Declined: the rung bound on real infra. Not a failure — it is a fact about the
# cluster rather than the release, and it is the verdict this leg cannot
# manufacture — but it must be reported loudly rather than passing silently.
cap_reset
CAP_GATE_STATUS="True"
CAP_GATE_REASON="PodsUnschedulable"
CAP_GATE_MESSAGE="job intake is gated: no node can place the worker"
rc=0
capacity_leg >"${CAP_OUT}" 2>&1 || rc=$?
die_if_killed "a declined placeability rung" "$rc"
out="$(cat "${CAP_OUT}")"
if ((rc == 0)); then
	echo "ok   a declined placeability rung passes the leg"
else
	echo "FAIL a declined placeability rung must not fail the gate" >&2
	fails=$((fails + 1))
fi
check_contains "a decline is reported" "DECLINED — reason=PodsUnschedulable" "${out}"
check_contains "the decline is qualified as possibly stale (Q1035)" "stale" "${out}"
check_contains "the decline carries the rung's own message" \
	"no node can place the worker" "${out}"
check_contains "the decline is recorded as driven" \
	"placeability rung DECLINED" "${CAPACITY_DRIVEN}"
cap_reset

# restore_e2e_quota is what teardown reaches for after a gate killed mid-leg, so
# it has to put the ceiling back from nothing but the recorded value.
printf '2' >"${CAP_HARD_FILE}"
E2E_QUOTA_RESTORE="6"
restore_e2e_quota
check "teardown restores a ceiling a killed gate left tight" "6" "$(cap_hard)"
check "a completed restore leaves nothing to undo" "" "${E2E_QUOTA_RESTORE}"

# And it is a no-op when the gate never tightened anything — teardown runs it on
# every exit, including the ones that never reached the leg.
cap_reset
E2E_QUOTA_RESTORE=""
restore_e2e_quota
check "an untightened ceiling is left alone" "6" "$(cap_hard)"
check "a no-op restore issues no patch" "0" "$(cap_patches)"


# --- the soak reading and the mirror census -------------------
#
# Both legs are READINGS: they must report what they found and must never fail
# the gate, because a negative reading is evidence the release exists to gather.
# So every case below asserts the report text AND that the leg returned 0.

PROJECT=p ZONE=z CLUSTER=c
SOAK_TMP="$(mktemp -d)"
SCRIPT_DIR="${SOAK_TMP}/soak-bin"
mkdir -p "${SCRIPT_DIR}"
gke_get_credentials_and_verify() { :; }

# The census script stands in for the real one, returning the exit class a case
# is about. Its contract is the thing under test here, not its internals:
# 0 all clients labelled, 1 a finding, 2 a reading that could not be taken.
export FAKE_CENSUS_RC=0
cat >"${SCRIPT_DIR}/e2e-mirror-clients.sh" <<'CENSUS'
exit "${FAKE_CENSUS_RC:-0}"
CENSUS

# Every branch below must leave a record behind. The reports these legs print
# are read once, by whoever is watching the window; the record is what the plan
# is written from weeks later, so a branch that reports and does not record is a
# reading lost to scrollback -- the exact failure this wiring exists to close.
# progress_reading reads the path at call time, so pointing it here is enough.
RELEASE_READINGS_FILE="${SOAK_TMP}/readings.jsonl"
reading() { tail -1 "${RELEASE_READINGS_FILE}" | jq -r ".$1"; }
# Readings are read by id rather than by position: an assertion keyed on "the last
# line" grades whichever reading happened to record last.
reading_for() { jq -r --arg id "$1" --arg f "$2" 'select(.id==$id)|.[$f]' "${RELEASE_READINGS_FILE}" | tail -1; }

export FAKE_CENSUS_RC=0
: >"${RELEASE_READINGS_FILE}"
out="$(census_mirror_clients 2>&1)"; rc=$?
check "census: a clean reading returns 0" "0" "${rc}"
check_contains "census: a clean reading says so" "workload-labelled pod" "${out}"
check "census: a clean reading is recorded against Q1048" "Q1048" "$(reading id)"
check "census: a clean reading is recorded as a pass" "pass" "$(reading verdict)"

export FAKE_CENSUS_RC=1
: >"${RELEASE_READINGS_FILE}"
out="$(census_mirror_clients 2>&1)"; rc=$?
check "census: a FINDING does not fail the gate" "0" "${rc}"
check "census: a finding is recorded as a finding" "finding" "$(reading verdict)"
check_contains "census: a finding is called a finding" "FINDING" "${out}"
check_contains "census: a finding says why it is not this cluster's problem" "isolated topology" "${out}"

export FAKE_CENSUS_RC=2
: >"${RELEASE_READINGS_FILE}"
out="$(census_mirror_clients 2>&1)"; rc=$?
check "census: an untaken reading does not fail the gate" "0" "${rc}"
check_contains "census: an untaken reading is NOT graded as a pass" "NOT TAKEN" "${out}"
check "census: an untaken reading is recorded as not-taken" "not-taken" "$(reading verdict)"

# An unclassified exit is the one an author forgets. It is still a window that
# produced no reading, so it must record that rather than recording nothing.
export FAKE_CENSUS_RC=9
: >"${RELEASE_READINGS_FILE}"
out="$(census_mirror_clients 2>&1)"; rc=$?
check "census: an unclassified exit does not fail the gate" "0" "${rc}"
check "census: an unclassified exit is recorded as not-taken" "not-taken" "$(reading verdict)"
check_contains "census: an unclassified exit names the status" "exit 9" "$(reading detail)"

# A reading's detail is pasted into the v2 GA plan verbatim, so a cause guessed
# in advance becomes a plan claim nobody re-examines. The TTL hypothesis was
# wrong for the one window that hit this arm: the unresolved address was
# link-local and had never been a pod. It belongs in the echo, not the record.
export FAKE_CENSUS_RC=2
: >"${RELEASE_READINGS_FILE}"
out="$(census_mirror_clients 2>&1)"; rc=$?
check_not_contains "census: the untaken reading does not guess a cause" "reaped" "$(reading detail)"
check_not_contains "census: nor names the TTL as the reason" "TTL" "$(reading detail)"
check_contains "census: the operator still sees the hypothesis in the run output" "TTL" "${out}"

# --- soak_leg --------------------------------------------------------------
#
# kubectl is scripted per verb. The apply is fed from stdin, so it is drained:
# leaving it unread makes the heredoc land in the next command's input.
KLOG="${SOAK_TMP}/soak-kubectl.log"
FAKE_WAIT_RC=0
FAKE_KINDS_PRESENT=1
kubectl() {
	echo "$*" >>"${KLOG}"
	case "$1" in
	apply)
		cat >>"${SOAK_TMP}/soak-applied.yaml"
		return 0
		;;
	wait) return "${FAKE_WAIT_RC}" ;;
	delete) return 0 ;;
	get)
		case "$*" in
		*egressproxy\ soak-reading*) echo "    Ready=False reason=NoPool stalled" ;;
		*.v2.actions-gateway.com*)
			((FAKE_KINDS_PRESENT)) && echo "someresource/x"
			;;
		esac
		return 0
		;;
	esac
	return 0
}

: >"${KLOG}"
: >"${RELEASE_READINGS_FILE}"
: >"${SOAK_TMP}/soak-applied.yaml"
out="$(soak_leg 2>&1)"; rc=$?
check "soak: a clean run returns 0" "0" "${rc}"
check "soak: a clean run records Q1059 as a pass" "pass" "$(reading_for Q1059 verdict)"
check "soak: one run takes one reading and no more" "1" "$(wc -l <"${RELEASE_READINGS_FILE}" | tr -d ' ')"
check_contains "soak: the manufactured EgressProxy is v2" \
	"apiVersion: actions-gateway.com/v2" "$(cat "${SOAK_TMP}/soak-applied.yaml")"
check "soak: it is created in the standing tenant, not the e2e one" "gag-dogfood" \
	"$(awk '/^  namespace:/{print $2; exit}' "${SOAK_TMP}/soak-applied.yaml")"
check_contains "soak: the manufactured object is deleted again" \
	"delete egressproxy soak-reading" "$(cat "${KLOG}")"

# A proxy that never reconciles IS criterion 2's negative reading, so it prints
# the conditions and still returns 0 rather than rejecting the candidate.
FAKE_WAIT_RC=1
: >"${RELEASE_READINGS_FILE}"
out="$(soak_leg 2>&1)"; rc=$?
check "soak: an unready EgressProxy does not fail the gate" "0" "${rc}"
check_contains "soak: an unready EgressProxy is recorded as the reading" "did NOT reach Ready" "${out}"
# The five kinds are all present in this case, so a verdict derived from their
# count alone would read pass. It must follow the proxy instead.
check "soak: an unready EgressProxy makes Q1059 a finding, not a pass" "finding" \
	"$(reading_for Q1059 verdict)"
check_contains "soak: the Q1059 detail says the proxy is why" "did not reach Ready" \
	"$(reading_for Q1059 detail)"
FAKE_WAIT_RC=0

FAKE_KINDS_PRESENT=0
: >"${RELEASE_READINGS_FILE}"
out="$(soak_leg 2>&1)"; rc=$?
check "soak: a missing kind does not fail the gate" "0" "${rc}"
check_contains "soak: a missing kind is named as unmet" "criterion 2 is not met" "${out}"
check "soak: a missing kind records Q1059 as a finding" "finding" "$(reading_for Q1059 verdict)"
FAKE_KINDS_PRESENT=1

# The apply is the one path that returns early, so it is the one most likely to
# leave the window silent about criterion 2 entirely.
: >"${RELEASE_READINGS_FILE}"
kubectl() { case "$1" in apply) cat >/dev/null; return 1 ;; esac; return 0; }
out="$(soak_leg 2>&1)"; rc=$?
check "soak: a failed apply does not fail the gate" "0" "${rc}"
check "soak: a failed apply still records Q1059" "Q1059" "$(reading_for Q1059 id)"
check "soak: a failed apply records Q1059 as not-taken" "not-taken" "$(reading_for Q1059 verdict)"

# --- the DinD leg -----------------------------------------------------
#
# e2e_leg runs whatever E2E_VARIANT names, Kata by default. dind_leg must take
# the Kata tenant down before e2e-start.sh re-applies the dind overlay over the
# same namespace and RunnerSet, must hand e2e-start.sh the dind variant, and must
# skip the mirror census, which only the Kata tenant's mirror-only egress makes
# meaningful. Each case runs in a subshell so its stubs do not leak.

LEG_LOG="${SCRATCH}/legs.log"
leg_stubs() {
	bash() { printf 'bash %s variant=%s\n' "${1##*/}" "${E2E_VARIANT:-}" >>"${LEG_LOG}"; }
	dispatch_e2e_run() { E2E_RESOLVED_RUN_ID=42; }
	capture_worker_sizing() { :; }
	report_e2e_run() { :; }
	census_mirror_clients() { echo "census" >>"${LEG_LOG}"; }
}
# line_of NEEDLE — 1-based line of NEEDLE's first appearance in LEG_LOG, 0 if none.
line_of() {
	local n
	n="$(grep -nF -- "$1" "${LEG_LOG}" | head -1 | cut -d: -f1 || true)"
	echo "${n:-0}"
}

: >"${LEG_LOG}"
(leg_stubs; unset E2E_VARIANT; e2e_leg >/dev/null 2>&1)
check_contains "e2e leg: the Kata leg takes the mirror census" "census" "$(cat "${LEG_LOG}")"

: >"${LEG_LOG}"
(leg_stubs; unset E2E_VARIANT; dind_leg >/dev/null 2>&1)
log="$(cat "${LEG_LOG}")"
check_contains "dind leg: starts the e2e tenant as the dind variant" "bash e2e-start.sh variant=dind" "${log}"
check_not_contains "dind leg: skips the mirror census" "census" "${log}"
stop_at="$(line_of "bash e2e-stop.sh")"
start_at="$(line_of "bash e2e-start.sh")"
if ((stop_at > 0 && start_at > 0 && stop_at < start_at)); then
	check "dind leg: takes the Kata tenant down before starting the DinD one" "ok" "ok"
else
	check "dind leg: takes the Kata tenant down before starting the DinD one" "stop before start" "stop at ${stop_at}, start at ${start_at}"
fi

# --- the kata-plain job ----------------------------------------------
#
# WATCH_RC is the watched run's verdict, READY_RC the registration wait's.
kata_plain_case() {
	: >"${LEG_LOG}"
	local rc=0
	(
		set -e
		gke_get_credentials_and_verify() { :; }
		kubectl() {
			printf 'kubectl %s\n' "$*" >>"${LEG_LOG}"
			return "${READY_RC:-0}"
		}
		gh() {
			printf 'gh %s\n' "$*" >>"${LEG_LOG}"
			[[ "$1 $2" != "workflow run" ]] || echo "https://github.com/o/r/actions/runs/77"
		}
		bash() {
			printf 'bash %s %s timeout=%s\n' "${1##*/}" "$2" "${E2E_RUN_WATCH_TIMEOUT:-}" >>"${LEG_LOG}"
			return "${WATCH_RC:-0}"
		}
		# The gate's own shape: the leg's failure ends the process, teardown follows.
		trap cancel_unfinished_runs EXIT
		kata_plain_leg
	) >/dev/null 2>&1 || rc=$?
	echo "${rc}"
}

# The label is written twice; a drift would queue the job on no scale set.
check_contains "kata-plain: the runner input is the set's own label" \
	"runnerLabels: [${KATA_PLAIN_RUNNER}]" "$(cat "${REPO_ROOT}/deploy/dogfood-e2e/overlays/kata/kata-plain.yaml")"

check "kata-plain: a green run passes" 0 "$(kata_plain_case)"
log="$(cat "${LEG_LOG}")"
check_contains "kata-plain: routes the run to the set" "workflow run kata-plain.yml --repo ${REPO} --ref main -f runner=\"gag-ci-kata-plain\"" "${log}"
check_contains "kata-plain: watches the run it dispatched" "bash e2e-run-watch.sh 77 timeout=${KATA_PLAIN_WATCH_TIMEOUT}" "${log}"
check_not_contains "kata-plain: leaves a green run alone" "run cancel" "${log}"

check "kata-plain: a red run fails the gate" 124 "$(WATCH_RC=124 kata_plain_case)"
check_contains "kata-plain: cancels a run that did not pass" "gh run cancel 77" "$(cat "${LEG_LOG}")"

# A signal mid-watch must cancel too: the leg never returns to do it itself.
: >"${LEG_LOG}"
signal_rc=0
(
	set -e
	gke_get_credentials_and_verify() { :; }
	kubectl() { :; }
	gh() {
		printf 'gh %s\n' "$*" >>"${LEG_LOG}"
		[[ "$1 $2" != "workflow run" ]] || echo "https://github.com/o/r/actions/runs/78"
	}
	bash() { kill -TERM "${BASHPID}"; }
	trap cancel_unfinished_runs EXIT
	trap 'exit 143' TERM
	kata_plain_leg
) >/dev/null 2>&1 || signal_rc=$?
check "kata-plain: a signal ends the gate" 143 "${signal_rc}"
check_contains "kata-plain: a signal cancels the run" "gh run cancel 78" "$(cat "${LEG_LOG}")"

# GitHub accepting the connection and never answering must not hold the nodes.
hang_start="${SECONDS}"
(
	# shellcheck disable=SC2329  # reached through the sourced gate's functions
	gh() { command sleep 60; }
	KATA_PLAIN_RUN_ID=79 RUN_CANCEL_TIMEOUT=1
	cancel_unfinished_runs
) >/dev/null 2>&1
check "kata-plain: a hung cancel is abandoned" "yes" \
	"$( ((SECONDS - hang_start < 45)) && echo yes)"

check_contains "kata-plain: teardown cancels before the stop scripts" "yes" \
	"$([[ "$(declare -f teardown)" == *cancel_unfinished_runs*e2e-stop.sh* ]] && echo yes)"
check_contains "kata-plain: the kata leg runs it before recording evidence" "yes" \
	"$([[ "$(declare -f main)" == *kata_plain_leg\;*"evidence_leg kata"* ]] && echo yes)"

check "kata-plain: an unregistered set fails the gate" 1 "$(READY_RC=1 kata_plain_case)"
check_not_contains "kata-plain: queues nothing on an unregistered set" "workflow run" "$(cat "${LEG_LOG}")"

# --- the container job ------------------------------------------------
#
# WATCH_RC is the watched run's verdict.
container_job_case() {
	: >"${LEG_LOG}"
	local rc=0
	(
		set -e
		gh() {
			printf 'gh %s\n' "$*" >>"${LEG_LOG}"
			[[ "$1 $2" != "workflow run" ]] || echo "https://github.com/o/r/actions/runs/81"
		}
		bash() {
			printf 'bash %s %s timeout=%s\n' "${1##*/}" "$2" "${E2E_RUN_WATCH_TIMEOUT:-}" >>"${LEG_LOG}"
			return "${WATCH_RC:-0}"
		}
		trap cancel_unfinished_runs EXIT
		container_job_leg kata-dind
	) >/dev/null 2>&1 || rc=$?
	echo "${rc}"
}

check "container-job: a green run passes" 0 "$(container_job_case)"
log="$(cat "${LEG_LOG}")"
check_contains "container-job: routes the run to the e2e set" \
	"workflow run container-job.yml --repo ${REPO} --ref main -f runner=${GAG_E2E_RUNNER_INPUT}" "${log}"
check_contains "container-job: watches the run it dispatched" \
	"bash e2e-run-watch.sh 81 timeout=${CONTAINER_JOB_WATCH_TIMEOUT}" "${log}"
check_not_contains "container-job: leaves a green run alone" "run cancel" "${log}"

check "container-job: a red run fails the gate" 1 "$(WATCH_RC=1 container_job_case)"
check_contains "container-job: cancels a run that did not pass" "gh run cancel 81" "$(cat "${LEG_LOG}")"

# Each call has to sit between its tenant coming up and that leg's evidence.
main_body="$(declare -f main)"
check_contains "container-job: the kata leg runs it on the Kata tenant" "yes" \
	"$([[ "${main_body}" == *kata_plain_leg*"container_job_leg kata-dind"*"evidence_leg kata"* ]] && echo yes)"
check_contains "container-job: the dind leg runs it on the DinD tenant" "yes" \
	"$([[ "${main_body}" == *dind_leg*"container_job_leg privileged-dind"*"evidence_leg dind"* ]] && echo yes)"

# --- the rename leg ---------------------------------------------------
#
# A model of the AGC and GitHub behind fake kubectl and probe. Renaming the set
# registers the new name and starts the old one's retirement, which ends after
# four more reads. RN_FAULT breaks one link of that chain.
RN_DIR="${SCRATCH}/rename"
mkdir -p "${RN_DIR}"

# What the probe prints for a scale set, which github_scale_sets parses.
cat >"${RN_DIR}/probe" <<'STUB_BODY'
#!/usr/bin/env bash
set -euo pipefail
printf 'url=%s app=%s inst=%s dry=%s cleanup=%s key=%s\n' "${GITHUB_ORG_URL}" "${GITHUB_APP_ID}" \
	"${GITHUB_APP_INSTALLATION_ID}" "${PROBE_SCALESET_DRY_RUN}" "${PROBE_SCALESET_CLEANUP}" \
	"$(cat "${GITHUB_APP_PRIVATE_KEY}")" >>"${RN_DIR}/probe.log"
if [[ "${RN_FAULT:-}" == probe-fails ]]; then
	echo 'level=ERROR msg="probe failed" err="401 Unauthorized"' >&2
	exit 1
fi
echo 'time=t level=INFO msg="INVESTIGATION-E: cleanup — scale sets registered against this scope" count=2' >&2
[[ "${RN_FAULT:-}" != empty-listing ]] || exit 0
echo 'time=t level=INFO msg="INVESTIGATION-E: cleanup — registered scale set" id=7 name=gag-ci-scaleset runnerGroupId=1 labels=[gag-ci-scaleset]' >&2
while read -r id name; do
	echo "time=t level=INFO msg=\"INVESTIGATION-E: cleanup — registered scale set\" id=${id} name=${name} runnerGroupId=1 labels=[${name}]" >&2
done <"${RN_DIR}/github"
STUB_BODY
chmod +x "${RN_DIR}/probe"
export RN_DIR

rn_store() { # replace the modelled RunnerSet with stdin
	cat >"${RN_DIR}/set.next"
	mv "${RN_DIR}/set.next" "${RN_DIR}/set.json"
}

rn_rename() { # LABEL — what the AGC does on seeing the set's first label
	local id
	[[ "$(jq -r '.spec.label // ""' "${RN_DIR}/set.json")" != "$1" ]] || return 0
	id=$(($(cat "${RN_DIR}/next-id") + 1))
	echo "${id}" >"${RN_DIR}/next-id"
	jq --arg l "$1" '.spec.label = $l' "${RN_DIR}/set.json" | rn_store
	# An AGC that never acts on a rename leaves the record and GitHub alone.
	[[ "${RN_FAULT:-}" != rename-ignored || "$1" == "${RENAME_LABEL}" ]] || return 0
	jq --arg l "$1" --argjson id "${id}" '.status.scaleSets |= (map(.retiringSince = "t") + [{name: $l, id: $id}])
		| .status.conditions = [{type: "ScaleSetRetiring", status: (if (.status.scaleSets | length) > 1 then "True" else "False" end), reason: "Draining", message: "m"}]' \
		"${RN_DIR}/set.json" | rn_store
	echo "${id} $1" >>"${RN_DIR}/github"
	echo 4 >"${RN_DIR}/reads-left"
}

rn_tick() { # one read; the retirement ends once the reads run out
	local left gone
	left="$(cat "${RN_DIR}/reads-left")"
	gone="$(jq -r '.status.scaleSets[] | select(.retiringSince) | "\(.id) \(.name)"' "${RN_DIR}/set.json")"
	[[ -n "${gone}" && "${RN_FAULT:-}" != never-retires ]] || return 0
	if ((left > 0)); then
		echo "$((left - 1))" >"${RN_DIR}/reads-left"
		return 0
	fi
	jq '.status.scaleSets |= map(select(.retiringSince | not)) | .status.conditions[0].status = "False"' \
		"${RN_DIR}/set.json" | rn_store
	case "${RN_FAULT:-}" in
	no-event) ;;
	not-deleted) echo "ScaleSetNotDeleted: the name of scale set \"${gone#* }\" (id ${gone% *} on u) was released without deleting it" >>"${RN_DIR}/events" ;;
	*) echo "ScaleSetRetired: no job was left on scale set \"${gone#* }\" (id ${gone% *}), so it was deleted at GitHub" >>"${RN_DIR}/events" ;;
	esac
	if [[ "${RN_FAULT:-}" != not-deleted && "${RN_FAULT:-}" != left-at-github ]] &&
		[[ "${RN_FAULT:-}" != next-left-at-github || "${gone#* }" != "${RENAME_LABEL_NEXT}" ]]; then
		grep -vxF "${gone}" "${RN_DIR}/github" >"${RN_DIR}/github.next" || true
		mv "${RN_DIR}/github.next" "${RN_DIR}/github"
	fi
}

rn_kubectl() {
	local manifest label
	case "$*" in
	"apply -f -")
		manifest="$(cat)"
		label="$(awk -F'"' '/runnerLabels/ { print $2 }' <<<"${manifest}")"
		jq -r --arg l "${label}" '"apply " + $l + (if any(.status.scaleSets[]; .retiringSince) then " mid-retirement" else "" end)' \
			"${RN_DIR}/set.json" >>"${RN_DIR}/log"
		rn_rename "${label}"
		;;
	"get runnerset ci-rename -n gag-dogfood -o json")
		cat "${RN_DIR}/set.json"
		rn_tick
		;;
	"get events -n gag-dogfood "*"involvedObject.name=ci-rename"*)
		cat "${RN_DIR}/events"
		rn_tick
		;;
	"get secret github-app-v1 -n gag-dogfood "*) printf 'pem-bytes' | base64 ;;
	"get actionsgateway dogfood -n gag-dogfood "*) echo "https://github.com/octo/repo" ;;
	*)
		echo "unexpected kubectl $*" >>"${RN_DIR}/log"
		return 1
		;;
	esac
}

RN_NO_SET='{"status":{"scaleSets":[]}}'

# rename_case [SET] — from the RunnerSet state SET, or none, run the leg in the gate's own shape, teardown's restore
# included, and print its exit status.
rename_case() {
	local rc=0
	printf '%s\n' "${1:-${RN_NO_SET}}" >"${RN_DIR}/set.json"
	echo 100 >"${RN_DIR}/next-id"
	echo 0 >"${RN_DIR}/reads-left"
	: >"${RN_DIR}/github"
	: >"${RN_DIR}/log"
	: >"${RN_DIR}/probe.log"
	# An earlier run's Event for the same name, which this run must not count.
	echo 'ScaleSetRetired: no job was left on scale set "gag-ci-rename" (id 55), so it was deleted at GitHub' >"${RN_DIR}/events"
	(
		set -e
		WORKDIR="${RN_DIR}" PROBE_BIN="${RN_DIR}/probe" APP_ID=12 INSTALLATION_ID=34
		PROJECT=p ZONE=z CLUSTER=c RENAME_TIMEOUT=1000 RENAME_POLL_INTERVAL=100
		export RN_FAULT
		gke_get_credentials_and_verify() { :; }
		kubectl() { rn_kubectl "$@"; }
		# Moves the clock rename_wait reads, so each wait gets ten polls at any host load.
		sleep() { SECONDS=$((SECONDS + $1)); }
		trap restore_rename_set EXIT
		rename_leg
	) >"${RN_DIR}/out" 2>&1 || rc=$?
	echo "${rc}"
}

check "rename: a retired scale set passes" 0 "$(rename_case)"
check "rename: renames once and back once" "apply gag-ci-rename|apply gag-ci-rename-next|apply gag-ci-rename" \
	"$(paste -sd'|' "${RN_DIR}/log")"
check "rename: leaves GitHub the first name alone" "103 gag-ci-rename" "$(cat "${RN_DIR}/github")"
check_contains "rename: reports the retirement Event it matched" '(id 101)' "$(cat "${RN_DIR}/out")"
check "rename: lists the gateway's own scope, dry, with the key from the Secret" \
	"url=https://github.com/octo/repo app=12 inst=34 dry=true cleanup=true key=pem-bytes" \
	"$(sort -u "${RN_DIR}/probe.log")"

# A killed run leaves the set under its second name. Renaming it again before that
# name has retired would take the name back instead of registering it.
check "rename: a set an earlier run left renamed passes" 0 \
	"$(rename_case '{"spec":{"label":"gag-ci-rename-next"},"status":{"scaleSets":[{"name":"gag-ci-rename-next","id":90}]}}')"
check "rename: waits for the earlier run's name to retire" "apply gag-ci-rename|apply gag-ci-rename-next|apply gag-ci-rename" \
	"$(paste -sd'|' "${RN_DIR}/log")"

rn_ask() ( # SET — what the live-id and retiring conditions each print for it
	set_json="$1"
	kubectl() { printf '%s\n' "${set_json}"; }
	echo "live=$(rename_live_id gag-ci-rename) retiring=$(rename_retiring 7)"
)
RN_RETIRING='{"status":{"scaleSets":[{"name":"gag-ci-rename","id":7,"retiringSince":"t"}],"conditions":[{"type":"ScaleSetRetiring","status":"False"}]}}'
check "rename: a retiring record is not live, and needs the condition to count" "live= retiring=" \
	"$(rn_ask "${RN_RETIRING}")"
check "rename: the record and the condition together count" "live= retiring=retiring" \
	"$(rn_ask "${RN_RETIRING/False/True}")"

# rename_red NAME FAULT WHAT — FAULT fails the leg at the wait WHAT names, and
# the set still ends with its first name.
rename_red() {
	check "rename: $1 fails the gate" 1 "$(RN_FAULT="$2" rename_case)"
	check_contains "  ...at the wait for it" "error: not seen within 1000s: $3" "$(cat "${RN_DIR}/out")"
	check "  ...with the set renamed back" "apply gag-ci-rename" "$(awk 'END { print $1, $2 }' "${RN_DIR}/log")"
}
rename_red "a missing ScaleSetRetired Event" no-event "a ScaleSetRetired Event for gag-ci-rename (id 101)"
rename_red "a set the AGC never renamed" rename-ignored "ScaleSetRetiring=True for gag-ci-rename (id 101)"
rename_red "a retirement that never ends" never-retires "a ScaleSetRetired Event for gag-ci-rename (id 101)"
rename_red "a name released without a delete" not-deleted "a ScaleSetRetired Event for gag-ci-rename (id 101)"
check_contains "  ...and prints the Event that came instead" "Event ScaleSetNotDeleted:" "$(cat "${RN_DIR}/out")"
rename_red "a scale set GitHub still lists" left-at-github "GitHub listing gag-ci-rename-next (id 102) and no gag-ci-rename"
rename_red "a second name GitHub still lists" next-left-at-github "GitHub listing gag-ci-rename (id 103) and no gag-ci-rename-next"
rename_red "a listing that names nothing" empty-listing "GitHub listing gag-ci-rename (id 101)"
rename_red "a probe that cannot reach GitHub" probe-fails "GitHub listing gag-ci-rename (id 101)"
check_contains "  ...and says why" "401 Unauthorized" "$(cat "${RN_DIR}/out")"

check_contains "rename: the probe still prints the line the leg parses" \
	'registered scale set",' "$(cat "${REPO_ROOT}/cmd/probe/scaleset.go")"
check "rename: no workflow routes a job to either name" "" \
	"$(grep -rl 'gag-ci-rename' "${REPO_ROOT}/.github/workflows" || true)"
check "rename: teardown renames back before the stop scripts" "yes" \
	"$([[ "$(declare -f teardown)" == *restore_rename_set*e2e-stop.sh* ]] && echo yes)"
check "rename: the leg runs before its evidence is recorded" "yes" \
	"$([[ "$(declare -f main)" == *rename_leg\;*"evidence_leg rename"* ]] && echo yes)"

# The missing binary is found before anything bills, and only when it is needed.
probe_preflight() ( # LEG — preflight_probe's status with that leg selected and no binary
	rc=0
	select_legs "$1"
	PROBE="${SCRATCH}/absent" preflight_probe 2>/dev/null || rc=$?
	echo "${rc}"
)
check "rename: a missing probe binary fails preflight" 1 "$(probe_preflight rename)"
check "rename: a run without the leg needs no probe" 0 "$(probe_preflight kata)"

# --- the Dragonfly leg -----------------------------------------------
#
# dragonfly_leg follows dind_leg, so it must take the DinD tenant down, put the
# variant back to Kata (dind_leg exported dind), and hand e2e-start.sh the
# Dragonfly back end. The census and the Dragonfly readings run on it, and
# only on it; a red matrix still fails the gate after the readings are taken.

df_leg_stubs() {
	leg_stubs
	bash() {
		printf 'bash %s variant=%s backend=%s nodes=%s\n' "${1##*/}" "${E2E_VARIANT:-}" \
			"${E2E_MIRROR_BACKEND:-}" "${E2E_DRAGONFLY_NODES:-}" >>"${LEG_LOG}"
		[[ "${1##*/}" != e2e-run-watch.sh ]] || return "${FAKE_WATCH_RC:-0}"
	}
	dragonfly_readings() { echo "dragonfly-readings" >>"${LEG_LOG}"; }
}

: >"${LEG_LOG}"
(df_leg_stubs; E2E_VARIANT=dind; export E2E_VARIANT; unset E2E_MIRROR_BACKEND; dragonfly_leg >/dev/null 2>&1)
log="$(cat "${LEG_LOG}")"
check_contains "dragonfly leg: starts the e2e tenant as Kata on the Dragonfly back end, node client included" \
	"bash e2e-start.sh variant=kata backend=dragonfly nodes=1" "${log}"
check_contains "dragonfly leg: takes the mirror census" "census" "${log}"
check_contains "dragonfly leg: takes the Dragonfly readings" "dragonfly-readings" "${log}"
stop_at="$(line_of "bash e2e-stop.sh")"
start_at="$(line_of "bash e2e-start.sh")"
if ((stop_at > 0 && start_at > 0 && stop_at < start_at)); then
	check "dragonfly leg: takes the DinD tenant down before starting its own" "ok" "ok"
else
	check "dragonfly leg: takes the DinD tenant down before starting its own" "stop before start" "stop at ${stop_at}, start at ${start_at}"
fi

: >"${LEG_LOG}"
(df_leg_stubs; unset E2E_VARIANT E2E_MIRROR_BACKEND; e2e_leg >/dev/null 2>&1)
check_not_contains "e2e leg: the Distribution leg takes no Dragonfly readings" "dragonfly-readings" "$(cat "${LEG_LOG}")"
: >"${LEG_LOG}"
(df_leg_stubs; unset E2E_VARIANT E2E_MIRROR_BACKEND; dind_leg >/dev/null 2>&1)
check_not_contains "dind leg: takes no Dragonfly readings" "dragonfly-readings" "$(cat "${LEG_LOG}")"

: >"${LEG_LOG}"
rc=0
(df_leg_stubs; FAKE_WATCH_RC=1; unset E2E_VARIANT E2E_MIRROR_BACKEND; dragonfly_leg >/dev/null 2>&1) || rc=$?
check "dragonfly leg: a red matrix fails the leg" "1" "${rc}"
: >"${LEG_LOG}"
(df_leg_stubs; E2E_DRAGONFLY_NODES=0; dragonfly_leg >/dev/null 2>&1)
check_contains "dragonfly leg: E2E_DRAGONFLY_NODES=0 runs it without the node client" \
	"bash e2e-start.sh variant=kata backend=dragonfly nodes=0" "$(cat "${LEG_LOG}")"
check_contains "dragonfly leg: a red matrix still takes the readings" "dragonfly-readings" "$(cat "${LEG_LOG}")"

# --- the rootless legs -------------------------------------------------------
#
# They follow dragonfly_leg, which exports the Kata variant and the Dragonfly
# back end, so each must undo both, and each must dispatch its own workflow: the
# e2e matrix needs a kind cluster neither template can run.

rb_leg_stubs() {
	df_leg_stubs
	dispatch_e2e_run() {
		E2E_RESOLVED_RUN_ID=42
		echo "dispatch ${E2E_WORKFLOW:-e2e-test.yml}" >>"${LEG_LOG}"
	}
	progress_event() { :; }
}
: >"${LEG_LOG}"
(rb_leg_stubs; export E2E_VARIANT=kata E2E_MIRROR_BACKEND=dragonfly E2E_DRAGONFLY_NODES=1; rootless_leg rootless-buildkit rootless-build.yml >/dev/null 2>&1)
check "rootless-buildkit leg: swaps the tenant, then dispatches and watches its own workflow" \
	"bash e2e-stop.sh variant=kata backend=dragonfly nodes=1|bash e2e-start.sh variant=rootless-buildkit backend=distribution nodes=0|dispatch rootless-build.yml|bash e2e-run-watch.sh variant=rootless-buildkit backend=distribution nodes=0" \
	"$(paste -sd'|' "${LEG_LOG}")"
: >"${LEG_LOG}"
(rb_leg_stubs; export E2E_VARIANT=rootless-buildkit E2E_MIRROR_BACKEND=distribution E2E_DRAGONFLY_NODES=0; rootless_leg rootless-dind rootless-docker.yml >/dev/null 2>&1)
check "rootless-dind leg: swaps the tenant, then dispatches and watches its own workflow" \
	"bash e2e-stop.sh variant=rootless-buildkit backend=distribution nodes=0|bash e2e-start.sh variant=rootless-dind backend=distribution nodes=0|dispatch rootless-docker.yml|bash e2e-run-watch.sh variant=rootless-dind backend=distribution nodes=0" \
	"$(paste -sd'|' "${LEG_LOG}")"
rc=0
(rb_leg_stubs; FAKE_WATCH_RC=1; rootless_leg rootless-buildkit rootless-build.yml >/dev/null 2>&1) || rc=$?
check "rootless-buildkit leg: a red build fails the leg" "1" "${rc}"

# A run left queued would hold e2e-stop.sh's drain, and with it the nodes.
rb_teardown_case() {
	: >"${LEG_LOG}"
	(
		set -e
		rb_leg_stubs
		# shellcheck disable=SC2329  # reached through the sourced gate's functions
		gh() { echo "gh $*" >>"${LEG_LOG}"; }
		bash() {
			echo "bash ${1##*/} timeout=${E2E_RUN_WATCH_TIMEOUT:-}" >>"${LEG_LOG}"
			[[ "${1##*/}" != e2e-run-watch.sh ]] || return "${WATCH_RC}"
		}
		WATCH_RC="$1"
		trap cancel_unfinished_runs EXIT
		rootless_leg rootless-buildkit rootless-build.yml
	) >/dev/null 2>&1 || true
	cat "${LEG_LOG}"
}
check_contains "rootless-buildkit leg: teardown cancels a run that did not pass" \
	"gh run cancel 42" "$(rb_teardown_case 124)"
check_not_contains "rootless-buildkit leg: teardown leaves a green run alone" \
	"run cancel" "$(rb_teardown_case 0)"
check_contains "rootless-buildkit leg: bounds the watch by its own limit" \
	"bash e2e-run-watch.sh timeout=${ROOTLESS_WATCH_TIMEOUT}" "$(rb_teardown_case 0)"

# The census records one reading per mirror back end, so the Dragonfly leg's
# census cannot overwrite the plain Kata leg's in soak-readings.sh.
export FAKE_CENSUS_RC=0
: >"${RELEASE_READINGS_FILE}"
(unset E2E_MIRROR_BACKEND; census_mirror_clients >/dev/null 2>&1)
check "census: the Distribution leg keeps its criterion" "mirror-client-census" "$(reading criterion)"
(E2E_MIRROR_BACKEND=dragonfly; census_mirror_clients >/dev/null 2>&1)
check "census: the Dragonfly leg records under its own criterion" "mirror-client-census-dragonfly" "$(reading criterion)"

# An exported back end in the operator's shell must not reach the first two legs.
pinned="$(E2E_MIRROR_BACKEND=dragonfly command bash -c \
	'source "$1" >/dev/null 2>&1; echo "${E2E_MIRROR_BACKEND}"' _ "${REPO_ROOT}/scripts/dogfood/validate-release.sh")"
check "gate: an inherited mirror back end is pinned back to Distribution" "distribution" "${pinned}"

# --- dragonfly_probe: the probe pod the two network readings run in ----------
#
# The CONNECT probe runs in gag-registry-mirror, which enforces PSA restricted,
# so the manifest must carry the restricted fields or the pod is never admitted
# and both readings are lost to not-taken. The delete must run even when the
# create fails, so a half-made pod never outlives the gate.

PROBE_LOG="${SCRATCH}/probe-kubectl.log"
PROBE_MANIFEST="${SCRATCH}/probe-manifest.json"
probe_kubectl() {
	echo "kubectl $*" >>"${PROBE_LOG}"
	case "$1" in
	create) cat >"${PROBE_MANIFEST}"; return "${FAKE_CREATE_RC:-0}" ;;
	logs) echo "control 0 200" ;;
	esac
	return 0
}
: >"${PROBE_LOG}"
out="$(kubectl() { probe_kubectl "$@"; }; dragonfly_probe ns1 pod1 '{"app":"registry-mirror"}' 'echo hi')"
check "probe: prints the pod's log" "control 0 200" "${out}"
check "probe: the pod lands in the namespace asked for" "ns1" "$(jq -r .metadata.namespace "${PROBE_MANIFEST}")"
check "probe: carries the labels asked for" "registry-mirror" "$(jq -r '.metadata.labels.app' "${PROBE_MANIFEST}")"
check "probe: runs as non-root under PSA restricted" "true" "$(jq -r .spec.securityContext.runAsNonRoot "${PROBE_MANIFEST}")"
check "probe: sets a RuntimeDefault seccomp profile" "RuntimeDefault" "$(jq -r .spec.securityContext.seccompProfile.type "${PROBE_MANIFEST}")"
check "probe: drops every capability" "ALL" "$(jq -r '.spec.containers[0].securityContext.capabilities.drop[0]' "${PROBE_MANIFEST}")"
check "probe: forbids privilege escalation" "false" "$(jq -r '.spec.containers[0].securityContext.allowPrivilegeEscalation' "${PROBE_MANIFEST}")"
check "probe: runs the script it was given" "echo hi" "$(jq -r '.spec.containers[0].command[2]' "${PROBE_MANIFEST}")"
: >"${PROBE_LOG}"
(kubectl() { probe_kubectl "$@"; }; FAKE_CREATE_RC=1; dragonfly_probe ns1 pod1 '{}' 'x' >/dev/null)
check_contains "probe: a failed create still deletes the pod, detached" \
	"kubectl delete pod pod1 --namespace ns1 --ignore-not-found --wait=false" "$(cat "${PROBE_LOG}")"

# --- dragonfly_readings: readings, never gates -------------------------------
#
# Each case stubs the one read it is about and asserts the recorded verdict. A
# reading that could not be taken must never record as a pass, and no branch
# may fail the gate.

df_reading() { jq -r --arg c "$1" --arg f "$2" 'select(.id=="Q539" and .criterion==$c)|.[$f]' "${RELEASE_READINGS_FILE}" | tail -1; }

# dfdaemon's routing lines, in the shape the Dragonfly back-end plan measured on kind.
p2p_log() {
	local i
	for ((i = 0; i < $1; i++)); do echo "INFO proxy HTTPS request via dfdaemon by rule config"; done
	for ((i = 0; i < $2; i++)); do echo "INFO proxy HTTPS request directly to remote server"; done
}
run_p2p() {
	: >"${RELEASE_READINGS_FILE}"
	out="$(kubectl() { [[ "$1" == logs ]] && printf '%s' "${FAKE_SEED_LOG}"; return 0; }; dragonfly_p2p_reading 2>&1)"
}
FAKE_SEED_LOG="$(p2p_log 2 35)"; run_p2p
check "p2p: a request by rule records a pass" "pass" "$(df_reading p2p-path verdict)"
check "p2p: the pass carries both counts" "2 request(s) by P2P rule, 35 direct" "$(df_reading p2p-path detail)"
FAKE_SEED_LOG="$(p2p_log 0 12)"; run_p2p
check "p2p: direct requests and none by rule record a finding" "finding" "$(df_reading p2p-path verdict)"
check_contains "p2p: the finding names the wording it looked for" "by rule config" "${out}"
FAKE_SEED_LOG="INFO something else entirely"; run_p2p
check "p2p: a log with neither routing line is not-taken, never a pass" "not-taken" "$(df_reading p2p-path verdict)"
FAKE_SEED_LOG=""; run_p2p
check "p2p: an unreadable log is not-taken" "not-taken" "$(df_reading p2p-path verdict)"

# The two network readings, fed the probe's output directly.
run_net() {
	local fn="$1"
	: >"${RELEASE_READINGS_FILE}"
	# shellcheck disable=SC2329 # the stub is invoked by "${fn}", which shellcheck 0.11 cannot follow
	out="$(dragonfly_probe() { printf '%s\n' "${FAKE_PROBE_OUT}"; }; "${fn}" 2>&1)"; rc=$?
}

FAKE_PROBE_OUT=$'control 200\nseed 28 000'; run_net dragonfly_worker_reading
check "worker: the reading returns 0" "0" "${rc}"
check "worker: a timeout behind a working control records a pass" "pass" "$(df_reading worker-to-seed-proxy verdict)"
FAKE_PROBE_OUT=$'control 200\nseed 0 404'; run_net dragonfly_worker_reading
check "worker: an HTTP answer from the seed proxy records a finding" "finding" "$(df_reading worker-to-seed-proxy verdict)"
FAKE_PROBE_OUT=$'control 200\nseed 52 000'; run_net dragonfly_worker_reading
check "worker: an empty reply is still a connection, a finding" "finding" "$(df_reading worker-to-seed-proxy verdict)"
FAKE_PROBE_OUT=$'control 000\nseed 28 000'; run_net dragonfly_worker_reading
check "worker: a timeout with a dead control is not-taken" "not-taken" "$(df_reading worker-to-seed-proxy verdict)"
FAKE_PROBE_OUT=$'control 200\nseed 6 000'; run_net dragonfly_worker_reading
check "worker: a curl error that is neither is not-taken" "not-taken" "$(df_reading worker-to-seed-proxy verdict)"
FAKE_PROBE_OUT=""; run_net dragonfly_worker_reading
check "worker: no probe output is not-taken" "not-taken" "$(df_reading worker-to-seed-proxy verdict)"

FAKE_PROBE_OUT=$'control 0 200\nselfsigned 60 000'; run_net dragonfly_connect_reading
check "connect: the reading returns 0" "0" "${rc}"
check "connect: a TLS refusal behind a working control records a pass" "pass" "$(df_reading connect-upstream-tls verdict)"
FAKE_PROBE_OUT=$'control 0 200\nselfsigned 0 502'; run_net dragonfly_connect_reading
check "connect: a 5xx from the proxy is a refusal" "pass" "$(df_reading connect-upstream-tls verdict)"
FAKE_PROBE_OUT=$'control 0 200\nselfsigned 0 200'; run_net dragonfly_connect_reading
check "connect: a self-signed host answering 200 records a finding" "finding" "$(df_reading connect-upstream-tls verdict)"
check_contains "connect: the finding says what it means" "not verifying upstream TLS" "${out}"
FAKE_PROBE_OUT=$'control 7 000\nselfsigned 7 000'; run_net dragonfly_connect_reading
check "connect: a refusal behind a dead control is not-taken" "not-taken" "$(df_reading connect-upstream-tls verdict)"
FAKE_PROBE_OUT=""; run_net dragonfly_connect_reading
check "connect: no probe output is not-taken" "not-taken" "$(df_reading connect-upstream-tls verdict)"

# The node client's readings.
node_reading() { jq -r --arg c "$1" --arg f "$2" 'select(.id=="Q540" and .criterion==$c)|.[$f]' "${RELEASE_READINGS_FILE}" | tail -1; }
node_log() {
	local i
	for ((i = 0; i < $1; i++)); do echo "INFO proxy HTTP request via dfdaemon by rule config"; done
	for ((i = 0; i < $2; i++)); do echo "INFO all pieces are downloaded with scheduler host_id=x"; done
	for ((i = 0; i < $3; i++)); do echo "INFO all pieces are downloaded from source host_id=x"; done
}
run_node_p2p() {
	: >"${RELEASE_READINGS_FILE}"
	out="$(kubectl() { [[ "$1" == logs ]] && printf '%s' "${FAKE_NODE_LOG}"; return 0; }; dragonfly_node_p2p_reading 2>&1)"; rc=$?
}
FAKE_NODE_LOG="$(node_log 15 11 4)"; run_node_p2p
check "node p2p: the reading returns 0" "0" "${rc}"
check "node p2p: a task from peers records a pass" "pass" "$(node_reading node-p2p verdict)"
check "node p2p: the pass carries the counts" "11 task(s) from peers, 4 from source, 15 request(s) by rule" "$(node_reading node-p2p detail)"
FAKE_NODE_LOG="$(node_log 15 0 15)"; run_node_p2p
check "node p2p: requests by rule with no peer are not-taken, never a pass" "not-taken" "$(node_reading node-p2p verdict)"
FAKE_NODE_LOG="INFO dfdaemon started"; run_node_p2p
check "node p2p: no request by rule records a finding" "finding" "$(node_reading node-p2p verdict)"
check_contains "node p2p: the finding names the containerd restart" "not restarted" "${out}"
FAKE_NODE_LOG=""; run_node_p2p
check "node p2p: an unreadable log is not-taken" "not-taken" "$(node_reading node-p2p verdict)"

run_node_net() {
	: >"${RELEASE_READINGS_FILE}"
	out="$(
		kubectl() { [[ "$1" == get ]] && printf '%s' "${FAKE_HOST_IP}"; return 0; }
		dragonfly_probe() { printf '%s\n' "${FAKE_PROBE_OUT}"; }
		dragonfly_node_worker_reading 2>&1
	)"; rc=$?
}
FAKE_HOST_IP=10.142.0.16
FAKE_PROBE_OUT=$'control 200\nnode 28'; run_node_net
check "node worker: the reading returns 0" "0" "${rc}"
check "node worker: a timeout behind a working control records a pass" "pass" "$(node_reading worker-to-node-client verdict)"
check_contains "node worker: the pass names the address it aimed at" "10.142.0.16:4000" "$(node_reading worker-to-node-client detail)"
FAKE_PROBE_OUT=$'control 200\nnode 52'; run_node_net
check "node worker: an empty reply is a connection, a finding" "finding" "$(node_reading worker-to-node-client verdict)"
FAKE_PROBE_OUT=$'control 200\nnode 7'; run_node_net
check "node worker: a refusal is the node answering, a finding" "finding" "$(node_reading worker-to-node-client verdict)"
FAKE_PROBE_OUT=$'control 000\nnode 28'; run_node_net
check "node worker: a timeout with a dead control is not-taken" "not-taken" "$(node_reading worker-to-node-client verdict)"
FAKE_PROBE_OUT=""; run_node_net
check "node worker: no probe output is not-taken" "not-taken" "$(node_reading worker-to-node-client verdict)"
FAKE_HOST_IP=""; FAKE_PROBE_OUT=$'control 200\nnode 28'; run_node_net
check "node worker: no node client to aim at is not-taken, never a pass" "not-taken" "$(node_reading worker-to-node-client verdict)"

# The battery's exit classes. Its stand-in reads the namespace it was handed,
# because the gate's own TENANT_NAMESPACE is the standing tenant, and a probe
# run there would not ride a worker's path.
cat >"${SCRIPT_DIR}/e2e-mirror-validate.sh" <<'BATTERY'
echo "tenant=${TENANT_NAMESPACE}"
exit "${FAKE_BATTERY_RC:-0}"
BATTERY
run_battery() {
	: >"${RELEASE_READINGS_FILE}"
	out="$(dragonfly_battery_reading 2>&1)"; rc=$?
}
FAKE_BATTERY_RC=0; export FAKE_BATTERY_RC; run_battery
check "battery: the reading returns 0" "0" "${rc}"
check "battery: a clean run records a pass" "pass" "$(df_reading mirror-battery verdict)"
check_contains "battery: the probe runs in the e2e tenant" "tenant=${E2E_NAMESPACE}" "${out}"
FAKE_BATTERY_RC=1; run_battery
check "battery: a failed check does not fail the gate" "0" "${rc}"
check "battery: a failed check records a finding" "finding" "$(df_reading mirror-battery verdict)"
FAKE_BATTERY_RC=127; run_battery
check "battery: an unclassified exit records not-taken" "not-taken" "$(df_reading mirror-battery verdict)"
FAKE_BATTERY_RC=1

# The wrapper takes all four and never fails the gate, whatever they find.
: >"${RELEASE_READINGS_FILE}"
rc=0
# shellcheck disable=SC2329 # the stubs run under dragonfly_take, whose indirect call shellcheck cannot follow
(
	kubectl() { return 1; }
	dragonfly_probe() { :; }
	dragonfly_readings >/dev/null 2>&1
) || rc=$?
check "readings: a cluster that answers nothing does not fail the gate" "0" "${rc}"
: >"${RELEASE_READINGS_FILE}"
# shellcheck disable=SC2329 # the stubs run under dragonfly_take, whose indirect call shellcheck cannot follow
(
	kubectl() { return 1; }
	dragonfly_probe() { :; }
	E2E_DRAGONFLY_NODES=1
	dragonfly_readings >/dev/null 2>&1
)
check "readings: the node client's readings run when it is installed" "not-taken" "$(node_reading node-p2p verdict)"
: >"${RELEASE_READINGS_FILE}"
# shellcheck disable=SC2329 # the stubs run under dragonfly_take, whose indirect call shellcheck cannot follow
(
	kubectl() { return 1; }
	dragonfly_probe() { :; }
	E2E_DRAGONFLY_NODES=0
	dragonfly_readings >/dev/null 2>&1
)
check "readings: no node-client reading without the node client" "" "$(node_reading node-p2p verdict)"
check "readings: all four are recorded" "4" "$(jq -s 'map(select(.id=="Q539"))|length' "${RELEASE_READINGS_FILE}")"
check "readings: none of them reads as a pass" "0" "$(jq -s 'map(select(.id=="Q539" and .verdict=="pass"))|length' "${RELEASE_READINGS_FILE}")"

# The readings run at once. Each of the three slow probes holds until it
# has seen the other two start, so a serial run times the first one out, and the
# battery holds until both worker probes are done, so a record written as it is
# taken would land them ahead of it. One worker probe reports nothing while the
# other passes.
RDV="${SCRATCH}/readings-rendezvous"
rdv_wait() { # FILE... — 0 once every FILE exists, 1 after about 20s.
	local i f missing
	for ((i = 0; i < 200; i++)); do
		missing=0
		for f in "$@"; do [[ -e "${RDV}/${f}" ]] || missing=1; done
		((missing)) || return 0
		command sleep 0.1 # the suite stubs sleep
	done
	return 1
}
export -f rdv_wait
export RDV
cat >"${SCRIPT_DIR}/e2e-mirror-validate.sh" <<'BATTERY'
echo "kubeconfig=${KUBECONFIG:-unset}"
echo "battery" >>"${RDV}/events"
: >"${RDV}/battery-started"
rdv_wait worker-started node-started && : >"${RDV}/battery-overlapped"
rdv_wait worker-done node-done
echo "battery-end" >>"${RDV}/events"
exit 0
BATTERY
# shellcheck disable=SC2329 # the stubs run under dragonfly_take, whose indirect call shellcheck cannot follow
concurrent_readings() (
	kubectl() {
		case "$*" in
		*"${DRAGONFLY_SEED_SELECTOR}"*) echo "p2p" >>"${RDV}/events"; p2p_log 2 35 ;;
		*hostIP*) echo 10.142.0.16 ;;
		*"${DRAGONFLY_NODE_SELECTOR}"*) node_log 15 11 4 ;;
		esac
	}
	dragonfly_probe() {
		case "$2" in
		dragonfly-worker-probe)
			: >"${RDV}/worker-started"
			rdv_wait battery-started node-started && : >"${RDV}/worker-overlapped"
			: >"${RDV}/worker-done"
			return 1
			;;
		dragonfly-node-worker-probe)
			: >"${RDV}/node-started"
			rdv_wait battery-started worker-started && : >"${RDV}/node-overlapped"
			: >"${RDV}/node-done"
			printf 'control 200\nnode 28\n'
			;;
		dragonfly-connect-probe)
			echo "connect" >>"${RDV}/events"
			printf 'control 0 200\nselfsigned 60 000\n'
			;;
		esac
	}
	E2E_DRAGONFLY_NODES=1
	# Stands in for capture_worker_sizing, which e2e_leg waits for afterwards.
	(rdv_wait readings-returned) &
	local other="$!"
	dragonfly_readings 2>&1
	if kill -0 "${other}" 2>/dev/null; then : >"${RDV}/other-job-left"; fi
	# By name: a suite started in the background inherits INT ignored, which shows here too.
	trap -p INT TERM HUP | { grep -o dragonfly_interrupted || true; } >"${RDV}/traps-left"
	: >"${RDV}/readings-returned"
)
mkdir -p "${RDV}"
: >"${RELEASE_READINGS_FILE}"
out="$(KUBECONFIG=/shared/kubeconfig concurrent_readings)"
for actor in battery worker node; do
	if [[ -e "${RDV}/${actor}-overlapped" ]]; then got=yes; else got=no; fi
	check "readings: the ${actor} probe ran while the other two were running" "yes" "${got}"
done
check "readings: one record each, in a fixed order whatever order they finish in" \
	"mirror-battery=pass p2p-path=pass worker-to-seed-proxy=not-taken connect-upstream-tls=pass node-p2p=pass worker-to-node-client=pass" \
	"$(jq -r '"\(.criterion)=\(.verdict)"' "${RELEASE_READINGS_FILE}" | paste -sd' ' -)"
check "readings: the terminal shows them in the same order" \
	"mirror battery|P2P path|worker to seed proxy|CONNECT to a self-signed host|node P2P|worker to node client" \
	"$(grep -oE '^  (mirror battery|P2P path|worker to seed proxy|CONNECT to a self-signed host|node P2P|worker to node client)' <<<"${out}" | sed 's/^  //' | paste -sd'|' -)"
check "readings: the seed's log is read after the battery and before the CONNECTs" \
	"battery battery-end p2p connect" "$(paste -sd' ' - <"${RDV}/events")"
check_contains "battery: its credential fetch writes a kubeconfig of its own" \
	"/mirror-battery-kubeconfig" "$(grep '^kubeconfig=' <<<"${out}" || true)"
if [[ -e "${RDV}/other-job-left" ]]; then got=left; else got=waited; fi
check "readings: another background job is left to its owner" "left" "${got}"
check "readings: their interrupt traps end with them" "" "$(cat "${RDV}/traps-left")"

# With the stream disabled there is no file to append to, and no reading fails.
rm -rf "${RDV}" && mkdir -p "${RDV}"
rc=0
(RELEASE_READINGS_FILE="" concurrent_readings >/dev/null 2>&1) || rc=$?
check "readings: a disabled readings file does not fail the gate" "0" "${rc}"

# An interrupt ends the gate while the readings run, with no lane or probe left
# for teardown to run beside. The gate here is a process of its own, in a session
# of its own with INT at its default: a background bash ignores INT, and so would
# everything it starts. Each probe is a foreground child, as kubectl is, and
# outlives the test unless something stops it.
export REPO_ROOT
cat >"${SCRATCH}/interrupted-gate.sh" <<'GATE'
set -euo pipefail
shopt -s inherit_errexit
echo "$$" >"${RDV}/gate"
source "${REPO_ROOT}/scripts/dogfood/validate-release.sh"
PROJECT=p ZONE=z CLUSTER=c WORKDIR="${RDV}" SCRIPT_DIR="${RDV}" E2E_DRAGONFLY_NODES=1
gke_get_credentials_and_verify() { :; }
kubectl() { [[ "$*" != *hostIP* ]] || echo 10.142.0.16; }
dragonfly_probe() { bash "${RDV}/probe.sh" "$2"; }
teardown() {
	local rc="$?" i pid alive
	for ((i = 0; i < 50; i++)); do
		alive=0
		while read -r pid; do
			[[ ! "$(ps -o stat= -p "${pid}" || true)" =~ ^[^Z] ]] || alive=1
		done < <(cat "${RDV}"/probing-*)
		((alive)) || break
		sleep 0.1
	done
	echo "teardown rc=${rc} probes-alive=${alive}" >>"${RDV}/events"
}
trap teardown EXIT
dragonfly_readings
echo "carried on" >>"${RDV}/events"
GATE
interrupted_readings() { # SIGNAL — signal the gate mid-readings; events and eof land in RDV.
	local target i
	rm -rf "${RDV}" && mkdir -p "${RDV}"
	# shellcheck disable=SC2016 # expanded by the probe's own shell
	printf '%s\n' 'echo "$$" >"${RDV}/probing-$1"' 'exec sleep 60' >"${RDV}/probe.sh"
	# shellcheck disable=SC2016 # expanded by the battery's own shell
	printf '%s\n' 'bash "${RDV}/probe.sh" battery' 'exit 0' >"${RDV}/e2e-mirror-validate.sh"
	python3 -c 'import os, signal, sys
signal.signal(signal.SIGINT, signal.SIG_DFL)
os.setsid()
os.execvp("bash", ["bash", sys.argv[1]])' "${SCRATCH}/interrupted-gate.sh" 2>/dev/null | {
		cat >/dev/null
		: >"${RDV}/eof"
	} &
	rdv_wait probing-battery probing-dragonfly-worker-probe probing-dragonfly-node-worker-probe || true
	target="$(cat "${RDV}/gate")"
	# Ctrl-C reaches the terminal's whole process group; kill names one process.
	if [[ "$1" == INT ]]; then kill -INT -- "-${target}"; else kill "-$1" "${target}"; fi
	for ((i = 0; i < 100; i++)); do
		[[ ! -e "${RDV}/eof" ]] || break
		command sleep 0.1
	done
	[[ -e "${RDV}/eof" ]] || echo "output held open" >>"${RDV}/events"
	kill -KILL -- "-${target}" 2>/dev/null || true
	wait "$!" 2>/dev/null || true
}
for sig in INT:130 TERM:143 HUP:129; do
	interrupted_readings "${sig%:*}"
	check "readings: ${sig%:*} ends the gate, and its probes with it" \
		"teardown rc=${sig#*:} probes-alive=0" "$(paste -sd'|' - <"${RDV}/events")"
done
rm -f "${RDV}/late"
( # An interrupt ahead of the first lane, with a job the gate does not wait for.
	(command sleep 5 && : >"${RDV}/late") &
	echo "$!" >"${RDV}/other-job"
	dragonfly_interrupted 143
) && rc=0 || rc="$?"
stop_tree "$(cat "${RDV}/other-job")"
if [[ -e "${RDV}/late" ]]; then got=waited; else got=left; fi
check "readings: an interrupt before any lane waits for no other job" "143 left" "${rc} ${got}"
interrupted_readings KILL
check "readings: a killed gate's lanes do not hold its output open" "closed" \
	"$(cat "${RDV}/events" 2>/dev/null || echo closed)"

# --- --legs: run one leg alone, record each leg, mark the candidate once all pass ---

# One tag per shape of leg list a candidate can carry.
LEGS_REPO="${SCRATCH}/legs-repo"
git init -q "${LEGS_REPO}"
git -C "${LEGS_REPO}" config maintenance.auto false
mkdir -p "${LEGS_REPO}/scripts/dogfood/lib"
# legs_tag TAG LINE — commit LINE as the tag's gate-legs.sh.
legs_tag() {
	printf '%s\n' "$2" >"${LEGS_REPO}/scripts/dogfood/lib/gate-legs.sh"
	git -C "${LEGS_REPO}" add scripts
	git -C "${LEGS_REPO}" -c user.name=t -c user.email=t@example.invalid -c commit.gpgsign=false \
		commit -q --allow-empty -m "$1"
	git -C "${LEGS_REPO}" -c tag.gpgsign=false tag "$1"
}
# The `exit` proves the list is read, not run.
legs_tag v2.2.9-rc.1 $'GATE_LEGS_ALL=(kata crd-smoke soak storage dind dragonfly)\nexit 9'
legs_tag v2.3.0-rc.1 "$(grep '^GATE_LEGS_ALL=' "${REPO_ROOT}/scripts/dogfood/lib/gate-legs.sh")"
legs_tag v9.0.0-rc.1 "GATE_LEGS_ALL=(kata retired-leg)"
legs_tag v1.8.0-rc.1 "# no list"
# legs_main ARG... — the legs main settles on, read before it touches anything.
legs_main() (
	REPO_ROOT="${LEGS_REPO}"
	PROJECT=p CLUSTER=c ZONE=z REPO=o/r
	# shellcheck disable=SC2329  # main calls it
	require_cmd() {
		echo "${GATE_LEGS[*]}"
		exit 0
	}
	main "$@" 2>&1
)
check "legs: an older line's candidate runs only the legs its tag lists" \
	"kata crd-smoke soak storage dind dragonfly" "$(legs_main v2.2.9-rc.1)"
check "legs: an empty --legs, as CI passes it, does the same" \
	"kata crd-smoke soak storage dind dragonfly" "$(legs_main --legs "" v2.2.9-rc.1)"
check "legs: --legs still names a leg the tag does not list" "rename" "$(legs_main --legs rename v2.2.9-rc.1)"
check "legs: this tree's own list selects every leg in order" "${GATE_LEGS_ALL[*]}" "$(legs_main v2.3.0-rc.1)"
rc=0
got="$(legs_main v9.0.0-rc.1)" || rc=$?
check "legs: a listed leg the gate no longer runs is refused" "2" "${rc}"
check_contains "  ...naming it" "unknown leg 'retired-leg'" "${got}"
rc=0
got="$(legs_main v1.8.0-rc.1)" || rc=$?
check "legs: a tag with no list is refused" "2" "${rc}"
check_contains "  ...pointing at --legs" "name the ones to run with --legs" "${got}"
rc=0
got="$(legs_main v3.0.0-rc.1)" || rc=$?
check "legs: a tag this checkout lacks is refused" "2" "${rc}"
check_contains "  ...saying how to fetch it" "git fetch origin tag v3.0.0-rc.1" "${got}"
select_legs all
check "legs: 'all' selects every leg" "kata crd-smoke soak storage rename dind dragonfly rootless-buildkit rootless-dind" "${GATE_LEGS[*]}"
# Order is the gate's, never the caller's: dind and dragonfly each take down the
# tenant the leg before them left up.
select_legs "dragonfly, kata,dragonfly"
check "legs: a list runs in the gate's order, once each" "kata dragonfly" "${GATE_LEGS[*]}"
rc=0
select_legs "kata,dragonfli" 2>"${SCRATCH}/legs-err" || rc=$?
check "legs: an unknown leg is a usage error" "2" "${rc}"
check_contains "  ...that names the legs the gate runs" "kata crd-smoke soak storage rename dind dragonfly rootless-buildkit rootless-dind" "$(cat "${SCRATCH}/legs-err")"
rc=0
select_legs "," 2>/dev/null || rc=$?
check "legs: a list naming no leg is a usage error" "2" "${rc}"
select_legs "dind"
rc=0
leg_selected dind || rc=$?
check "legs: a named leg is selected" "0" "${rc}"
rc=0
leg_selected kata || rc=$?
check "legs: an unnamed leg is not" "1" "${rc}"

# Every leg's JUnit report is downloaded and summarised. The gh stub
# fails the way the real CLI does when e2e-report.xml already exists in --dir
# ("error extracting"), so legs sharing one folder lose every report after the
# first; the summary script is stubbed to log which report it was handed.
REPORT_LOG="${SCRATCH}/report.log"
: >"${REPORT_LOG}"
(
	WORKDIR="${SCRATCH}/report-workdir"
	gh() {
		local dir=""
		while (($#)); do
			[[ "$1" == "--dir" ]] && dir="$2"
			shift
		done
		# --pattern puts each artifact in a folder named for it.
		local art="${dir}/e2e-junit-report-kindnet"
		[[ -e "${art}/e2e-report.xml" ]] && return 1
		mkdir -p "${art}" && : >"${art}/e2e-report.xml"
	}
	bash() { printf 'summary %s\n' "$2" >>"${REPORT_LOG}"; }
	report_e2e_run 111 >"${SCRATCH}/report.out"
	report_e2e_run 222 >>"${SCRATCH}/report.out"
	report_e2e_run 333 >>"${SCRATCH}/report.out"
)
check "e2e report: every leg's run is summarised" "3" "$(grep -c '^summary ' "${REPORT_LOG}")"
check_contains "e2e report: the second leg's report is its own file" "/e2e-report/222/e2e-junit-report-kindnet/e2e-report.xml" "$(cat "${REPORT_LOG}")"
check_contains "e2e report: the header names the run" "=== e2e report: run 222, e2e-junit-report-kindnet ===" "$(cat "${SCRATCH}/report.out")"
check "e2e report: no leg is skipped as missing" "0" "$(grep -c 'skipping the report' "${SCRATCH}/report.out" || true)"

# The evidence publish reads: the candidate's commit, then each leg as it
# passes. The commit is the remote's answer for the tag.
EVIDENCE_COMMIT=1111111111111111111111111111111111111111
# shellcheck disable=SC2329  # reached through retry_backoff in gh_retry
gh() {
	case "$*" in
	*"/commits/v9.9.0-rc.1"*) echo "${EVIDENCE_COMMIT}" ;;
	*) return 1 ;;
	esac
}
GAG_IMAGE_TAG="v9.9.0-rc.1"
GATE_EVIDENCE_FILE="${SCRATCH}/evidence.txt"
evidence_start
evidence_leg kata
evidence_leg dind
check "evidence: the tag, its commit, then each passed leg" \
	"tag v9.9.0-rc.1 commit ${EVIDENCE_COMMIT} leg kata leg dind" "$(xargs <"${GATE_EVIDENCE_FILE}")"

# A local run says before it spends that publish cannot use it, and names the
# tag's CI gate run when that run is waiting for approval; a CI run says neither.
gh() {
	case "$*" in
	*"validate-candidate.yml"*"--status waiting"*) echo 4242 ;;
	*) return 1 ;;
	esac
}
REPO="octo/repo"
GAG_IMAGE_TAG="v9.9.0-rc.1"
notice="$(GATE_EVIDENCE_FILE="" local_run_notice)"
check "local notice: says publish cannot use a local run" "yes" \
	"$([[ "${notice}" == *"records nothing publish reads"* ]] && echo yes || echo no)"
check "local notice: names the waiting CI gate run" "yes" \
	"$([[ "${notice}" == *"https://github.com/octo/repo/actions/runs/4242"* ]] && echo yes || echo no)"
gh() { return 1; }
notice="$(GATE_EVIDENCE_FILE="" local_run_notice)"
check "local notice: no waiting run, no run named" "no" \
	"$([[ "${notice}" == *"actions/runs/"* ]] && echo yes || echo no)"
notice="$(GATE_EVIDENCE_FILE="${SCRATCH}/evidence.txt" local_run_notice)"
check "local notice: a CI run prints nothing" "" "${notice}"

# A commit the gate cannot resolve stops the run before it spends: evidence that
# names no commit is evidence publish cannot use.
# shellcheck disable=SC2329  # reached through retry_backoff in gh_retry
gh() { return 1; }
rc=0
GH_RETRIES=0 GH_RETRY_DELAY=0 evidence_start 2>/dev/null || rc=$?
check "evidence: an unresolvable commit fails the start" "1" "${rc}"

# A local run sets no file and writes nothing; so does a branch build's tag.
rm -f "${GATE_EVIDENCE_FILE}"
GATE_EVIDENCE_FILE=""
evidence_start
evidence_leg kata
check "evidence: no file is written when none is asked for" "absent" "$([[ -e "${SCRATCH}/evidence.txt" ]] && echo present || echo absent)"
GATE_EVIDENCE_FILE="${SCRATCH}/evidence.txt"
GAG_IMAGE_TAG="claude-branch-build"
evidence_start
evidence_leg kata
check "evidence: a non-candidate tag writes none" "absent" "$([[ -e "${SCRATCH}/evidence.txt" ]] && echo present || echo absent)"
GATE_EVIDENCE_FILE=""
gh() { scripted_gh "$@"; }

# --- the storage leg runs the RC's signed sweep and reads storedVersions -
#
# Stubbed at the edges — release download, cosign, helm, kubectl, the binary —
# so each case is the evidence one tool hands back. What is asserted is that an
# unverified binary never runs and a CRD left listing an older version fails.

(
	uname() { case "$1" in -s) echo Linux ;; -m) echo x86_64 ;; esac; }
	check "storage: linux x86_64 maps to the linux-amd64 asset" "linux-amd64" "$(migrate_platform)"
	uname() { case "$1" in -s) echo Darwin ;; -m) echo arm64 ;; esac; }
	check "storage: darwin arm64 maps to the darwin-arm64 asset" "darwin-arm64" "$(migrate_platform)"
	uname() { case "$1" in -s) echo Linux ;; -m) echo riscv64 ;; esac; }
	rc=0
	migrate_platform >/dev/null 2>&1 || rc=$?
	check "storage: an arch with no release asset is refused" "1" "${rc}"
)

STORAGE_DIR="${SCRATCH}/storage"
mkdir -p "${STORAGE_DIR}"
STORAGE_LOG="${STORAGE_DIR}/calls.log"
# sha256_of FILE — the digest SHA256SUMS records, on whichever tool this host has.
sha256_of() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1" | awk '{ print $1 }'
	else
		shasum -a 256 "$1" | awk '{ print $1 }'
	fi
}

# The fake binary logs its argv, so a case can tell whether it ever ran.
storage_fixture() {
	local sums_entry="$1" cosign_rc="$2"
	rm -rf "${STORAGE_DIR}/work" && mkdir -p "${STORAGE_DIR}/work"
	: >"${STORAGE_LOG}"
	printf '#!/bin/sh\necho "gag-migrate $*" >>"%s"\n' "${STORAGE_LOG}" >"${STORAGE_DIR}/bin"
	# shellcheck disable=SC2016 # $1 is the stub's own argument, expanded when it runs
	printf '#!/bin/sh\necho "cosign $1" >>"%s"\nexit %s\n' "${STORAGE_LOG}" "${cosign_rc}" >"${STORAGE_DIR}/cosign"
	chmod +x "${STORAGE_DIR}/cosign"
	local digest
	digest="$(sha256_of "${STORAGE_DIR}/bin")"
	case "${sums_entry}" in
	match) printf '%s  gag-migrate-v1.10.0-rc.1-linux-amd64\n' "${digest}" >"${STORAGE_DIR}/SHA256SUMS" ;;
	mismatch) printf '%064d  gag-migrate-v1.10.0-rc.1-linux-amd64\n' 0 >"${STORAGE_DIR}/SHA256SUMS" ;;
	absent) printf '%s  gag-migrate-v1.10.0-rc.1-darwin-arm64\n' "${digest}" >"${STORAGE_DIR}/SHA256SUMS" ;;
	esac
}

# storedVersions as `kubectl get crd -o json` returns them; FAKE_STORED overrides
# one CRD's value.
FAKE_STORED=""
fake_crd_json() {
	local crd items=() stored
	for crd in "${STORAGE_CRDS[@]}"; do
		stored='["v2"]'
		[[ "${FAKE_STORED%% *}" == "${crd}" ]] && stored="${FAKE_STORED#* }"
		items+=("{\"metadata\":{\"name\":\"${crd}\"},\"status\":{\"storedVersions\":${stored}}}")
	done
	local IFS=,
	printf '{"items":[%s]}\n' "${items[*]}"
}

storage_case() (
	WORKDIR="${STORAGE_DIR}/work"
	COSIGN_BIN="${STORAGE_DIR}/cosign"
	GAG_IMAGE_TAG="v1.10.0-rc.1"
	REPO="octo/repo" PROJECT=p ZONE=z CLUSTER=c
	migrate_platform() { echo linux-amd64; }
	gke_get_credentials_and_verify() { echo "pin" >>"${STORAGE_LOG}"; }
	gh_retry() {
		cp "${STORAGE_DIR}/bin" "${WORKDIR}/gag-migrate-v1.10.0-rc.1-linux-amd64"
		cp "${STORAGE_DIR}/SHA256SUMS" "${WORKDIR}/SHA256SUMS"
		: >"${WORKDIR}/SHA256SUMS.cosign.bundle"
	}
	# Helm 4.2.3 prints an OCI pull's banner on stdout, so a stub that prints
	# nothing hides the one way capturing its output breaks.
	helm() {
		echo "helm $*" >>"${STORAGE_LOG}"
		local arg ref="" untardir=""
		while (($#)); do
			arg="$1"
			shift
			case "${arg}" in
			oci://*) ref="${arg}" ;;
			--untardir) untardir="$1" ;;
			esac
		done
		[[ -n "${ref}" ]] && printf 'Pulled: %s\nDigest: sha256:0\n' "${ref#oci://}"
		if [[ -n "${untardir}" ]]; then
			mkdir -p "${untardir}/actions-gateway/crds"
			printf 'apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\n' \
				>"${untardir}/actions-gateway/crds/crd.yaml"
		else
			printf -- '---\napiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\n'
		fi
	}
	kubectl() {
		case "$1" in
		apply)
			echo "kubectl $*" >>"${STORAGE_LOG}"
			if grep -q '^Pulled:' "$3"; then
				echo 'error: error validating data: [apiVersion not set, kind not set]' >&2
				return 1
			fi
			;;
		get) fake_crd_json ;;
		esac
	}
	storage_leg
)

storage_fixture match 0
rc=0
storage_case >"${STORAGE_DIR}/out" 2>&1 || rc=$?
check "storage: a verified binary and a pruned cluster pass" "0" "${rc}"
check "storage: the order is pin, chart CRDs, apply, verify, preview, sweep" \
	"pin|helm pull oci://ghcr.io/octo/charts/actions-gateway --version 1.10.0-rc.1 --untar --untardir ${STORAGE_DIR}/work/chart|helm show crds ${STORAGE_DIR}/work/chart/actions-gateway|kubectl apply -f ${STORAGE_DIR}/work/actions-gateway-crds.yaml|cosign verify-blob|gag-migrate storage-version --context gke_p_z_c|gag-migrate storage-version --context gke_p_z_c --apply --assume-yes" \
	"$(paste -sd'|' "${STORAGE_LOG}")"

storage_fixture match 0
FAKE_STORED='egressproxies.actions-gateway.com ["v2beta1","v2"]'
rc=0
storage_case >"${STORAGE_DIR}/out" 2>&1 || rc=$?
FAKE_STORED=""
check "storage: a CRD still listing v2beta1 after the sweep fails the leg" "1" "${rc}"
check_contains "  ...and names it" 'egressproxies.actions-gateway.com ["v2beta1","v2"]' "$(cat "${STORAGE_DIR}/out")"

for sums in mismatch absent; do
	storage_fixture "${sums}" 0
	rc=0
	storage_case >"${STORAGE_DIR}/out" 2>&1 || rc=$?
	check "storage: a checksum ${sums} fails the leg" "1" "${rc}"
	check_not_contains "  ...before the binary runs (${sums})" "gag-migrate" "$(cat "${STORAGE_LOG}")"
done

storage_fixture match 1
rc=0
storage_case >"${STORAGE_DIR}/out" 2>&1 || rc=$?
check "storage: a SHA256SUMS signature cosign rejects fails the leg" "1" "${rc}"
check_not_contains "  ...before the binary runs (signature)" "gag-migrate" "$(cat "${STORAGE_LOG}")"

# --- crd_smoke: a rejected signature never reaches the apply ------------------
#
# Called through `||`, so errexit is off for the whole body: only the explicit
# returns stop it (bash-style.md § set -e stops at a caller's if, || or &&).

crd_smoke_case() (
	WORKDIR="${STORAGE_DIR}/work"
	COSIGN_BIN="${STORAGE_DIR}/cosign"
	GAG_IMAGE_TAG="v1.10.0-rc.1" REPO="octo/repo" PROJECT=p ZONE=z CLUSTER=c
	gke_get_credentials_and_verify() { :; }
	gh_retry() { :; }
	kubectl() { echo "kubectl $*" >>"${STORAGE_LOG}"; }
	crd_smoke
)

storage_fixture match 1
rc=0
crd_smoke_case >"${STORAGE_DIR}/out" 2>&1 || rc=$?
check "crd-smoke: a signature cosign rejects fails the leg" "1" "${rc}"
check_not_contains "  ...before the manifest is applied" "kubectl apply" "$(cat "${STORAGE_LOG}")"

storage_fixture match 0
rc=0
crd_smoke_case >"${STORAGE_DIR}/out" 2>&1 || rc=$?
check "crd-smoke: a verified manifest is applied and checked" "0" "${rc}"
check_contains "  ...server-side" "kubectl apply --server-side -f ${STORAGE_DIR}/work/actions-gateway-crds-v2.yaml" "$(cat "${STORAGE_LOG}")"

# The CI wait returns on the images, so a leg that reads what chart-publish
# produces waits for the whole run itself, and a red run stops it before any read.
AWAIT_DIR="${STORAGE_DIR}/await"
mkdir -p "${AWAIT_DIR}"
cat >"${AWAIT_DIR}/wait-for-publish.sh" <<STUB_BODY
#!/usr/bin/env bash
echo "wait-for-publish \$*" >>"${AWAIT_DIR}/calls"
exit "\${FAKE_AWAIT_RC:-0}"
STUB_BODY
for leg in crd_smoke storage; do
	storage_fixture match 0
	: >"${AWAIT_DIR}/calls"
	rc=0
	(SCRIPT_DIR="${AWAIT_DIR}" GATE_AWAIT_PUBLISH_RUN=1 FAKE_AWAIT_RC=1 "${leg}_case") >"${STORAGE_DIR}/out" 2>&1 || rc=$?
	check "await: a red publish run fails ${leg} when the workflow asks" "1" "${rc}"
	check "  ...after asking for the whole run (no --images)" "wait-for-publish v1.10.0-rc.1" "$(cat "${AWAIT_DIR}/calls")"
	check_not_contains "  ...before anything is downloaded" "cosign" "$(cat "${STORAGE_LOG}")"

	storage_fixture match 0
	: >"${AWAIT_DIR}/calls"
	rc=0
	(SCRIPT_DIR="${AWAIT_DIR}" GATE_AWAIT_PUBLISH_RUN=1 "${leg}_case") >"${STORAGE_DIR}/out" 2>&1 || rc=$?
	check "await: a green publish run lets ${leg} pass" "0" "${rc}"

	storage_fixture match 0
	: >"${AWAIT_DIR}/calls"
	rc=0
	(SCRIPT_DIR="${AWAIT_DIR}" FAKE_AWAIT_RC=1 "${leg}_case") >"${STORAGE_DIR}/out" 2>&1 || rc=$?
	check "await: without the workflow's flag ${leg} does not wait" "0" "${rc}"
	check "  ...and never calls the wait" "" "$(cat "${AWAIT_DIR}/calls")"
done

# The deploy hands setup.sh the candidate's published chart, and in CI waits
# for the publish run that pushes it before it scales anything. The e2e node is
# started after the CPU reservation and before CI is routed, and only when the
# Kata leg will use it.
DEPLOY_DIR="${SCRATCH}/deploy"
mkdir -p "${DEPLOY_DIR}"
cat >"${DEPLOY_DIR}/setup.sh" <<STUB_BODY
#!/usr/bin/env bash
echo "setup.sh chart=\${GAG_CHART:-} version=\${GAG_CHART_VERSION:-}" >>"${DEPLOY_DIR}/order"
STUB_BODY
cat >"${DEPLOY_DIR}/start.sh" <<STUB_BODY
#!/usr/bin/env bash
echo "start.sh" >>"${DEPLOY_DIR}/order"
STUB_BODY
cat >"${DEPLOY_DIR}/wait-for-publish.sh" <<STUB_BODY
#!/usr/bin/env bash
echo "wait-for-publish \$*" >>"${DEPLOY_DIR}/order"
exit "\${FAKE_AWAIT_RC:-0}"
STUB_BODY
deploy_order() (
	SCRIPT_DIR="${DEPLOY_DIR}" GATE_LEGS=("$@") PROJECT=p ZONE=z CLUSTER=c GAG_IMAGE_TAG=v1.10.0-rc.1
	REPO="octo/repo"
	scale_system_pool() { echo "scale_system_pool $1" >>"${DEPLOY_DIR}/order"; }
	reserve_cpu_budget() { echo "reserve_cpu_budget" >>"${DEPLOY_DIR}/order"; }
	gcloud() { echo "gcloud $*" >>"${DEPLOY_DIR}/order"; }
	: >"${DEPLOY_DIR}/order"
	rc=0
	deploy_leg >/dev/null 2>&1 || rc=$?
	echo "rc=${rc}"
	paste -sd'|' "${DEPLOY_DIR}/order"
)
CANDIDATE_SETUP="setup.sh chart=oci://ghcr.io/octo/charts/actions-gateway version=1.10.0-rc.1"
check "deploy: setup.sh is handed the candidate's published chart and version" \
	"rc=0|scale_system_pool 2|${CANDIDATE_SETUP}|reserve_cpu_budget|start.sh" \
	"$(deploy_order crd-smoke | paste -sd'|' -)"
check "deploy: in CI the whole publish run is awaited before anything scales" \
	"rc=0|wait-for-publish v1.10.0-rc.1|scale_system_pool 2|${CANDIDATE_SETUP}|reserve_cpu_budget|start.sh" \
	"$(GATE_AWAIT_PUBLISH_RUN=1 deploy_order crd-smoke | paste -sd'|' -)"
check "deploy: a red publish run stops the deploy before anything scales" \
	"rc=1|wait-for-publish v1.10.0-rc.1" \
	"$(GATE_AWAIT_PUBLISH_RUN=1 FAKE_AWAIT_RC=1 deploy_order crd-smoke | paste -sd'|' -)"
check "e2e node: started after the CPU reservation and before CI is routed" \
	"rc=0|scale_system_pool 2|${CANDIDATE_SETUP}|reserve_cpu_budget|gcloud container clusters resize c --project=p --node-pool=e2e --num-nodes=1 --zone=z --quiet --async|start.sh" \
	"$(deploy_order kata crd-smoke | paste -sd'|' -)"
prewarm_rc=0
(
	GATE_LEGS=(kata) PROJECT=p ZONE=z CLUSTER=c
	gcloud() { return 1; }
	prewarm_e2e_node
) >"${SCRATCH}/prewarm.out" 2>&1 || prewarm_rc=$?
check "e2e node: a refused resize does not fail the gate" 0 "${prewarm_rc}"
check_contains "  ...and says what it costs" "e2e-prewarm: warning:" "$(cat "${SCRATCH}/prewarm.out")"

# The Dragonfly leg empties the e2e pool after the DinD tenant is down and
# before its own e2e_leg dispatches, and a pool that will not empty is a warning.
DF_DIR="${SCRATCH}/dragonfly"
mkdir -p "${DF_DIR}"
cat >"${DF_DIR}/e2e-stop.sh" <<STUB_BODY
#!/usr/bin/env bash
echo "e2e-stop.sh" >>"${DF_DIR}/order"
STUB_BODY
dragonfly_order() (
	SCRIPT_DIR="${DF_DIR}" E2E_POOL=e2e
	empty_node_pool() { echo "empty_node_pool $1" >>"${DF_DIR}/order"; return "${1:+${EMPTY_RC:-0}}"; }
	e2e_leg() { echo "e2e_leg" >>"${DF_DIR}/order"; }
	: >"${DF_DIR}/order"
	dragonfly_leg >"${DF_DIR}/out" 2>&1
	echo "rc=$?"
	paste -sd'|' "${DF_DIR}/order"
)
check "dragonfly: the e2e pool is emptied between the DinD teardown and the dispatch" \
	"rc=0|e2e-stop.sh|empty_node_pool e2e|e2e_leg" "$(dragonfly_order | paste -sd'|' - | sed 's/|$//')"
EMPTY_RC=1 dragonfly_order >"${DF_DIR}/res" 2>&1 || true
check "dragonfly: a pool that will not empty still runs the leg" \
	"rc=0|e2e-stop.sh|empty_node_pool e2e|e2e_leg" "$(paste -sd'|' "${DF_DIR}/res")"
check_contains "  ...and warns the reading may be warm" "e2e-pool-empty: warning:" "$(cat "${DF_DIR}/out")"

if ((fails > 0)); then
	echo "validate-release-test: ${fails} assertion(s) failed" >&2
	exit 1
fi
echo "validate-release-test: ok"
