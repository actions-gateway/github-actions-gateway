#!/usr/bin/env bash
#
# Unit tests for scripts/dogfood/e2e-mirror-hits.sh, the reading that says
# whether a job's pulls rode the mirrors. Why a hit is defined as it is:
# docs/development/testing.md § "The registry-mirror instruments on dogfood".
# Asserted here:
#
#   1. The parser matches the format it will meet: the fixture below is a
#      verbatim registry:3.1.1 proxy-mode capture.
#   2. The kubelet's `/v2/` probes do not count.
#   3. An instance whose log cannot be read is a FAIL with its own reason: the
#      expected set is the declared instance table, not what was received.
#   4. A mirror answering 500 to every pull accumulates content requests and
#      serves none, so content alone must not grade it green.
#   5. e2e-mirror-validate.sh's own requests are excluded by user agent, and
#      both directions are asserted.
#
# Sourced with E2E_MIRROR_HITS_LIB_ONLY=1 so main() does not run; `kubectl` is
# stubbed for the one case that needs it, so no cluster.
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
E2E_MIRROR_HITS_LIB_ONLY=1
export E2E_MIRROR_HITS_LIB_ONLY
# shellcheck source=scripts/dogfood/e2e-mirror-hits.sh
source "${REPO_ROOT}/scripts/dogfood/e2e-mirror-hits.sh"

fails=0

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

# --- the fixture -------------------------------------------------------------
#
# Captured from `docker logs` of registry:3.1.1 run in proxy mode with the
# Deployment's own env, probed with curl. Both line shapes are here, the
# structured logrus lines and the Combined Log Format access lines, because the
# parser has to pick the second out of the first. The curl lines are what
# e2e-mirror-validate.sh writes and the docker line is the shape a real pull
# writes; both in one fixture is what makes the probe exclusion testable.
#
# The client addresses are as captured and must not be restamped. A mirror
# behind the catalog-deny proxy logs 127.0.0.1 instead, and nothing here reads
# the address.
measured_log() {
	cat <<'LOG'
time="2026-08-28T15:22:58.1Z" level=info msg="using inmemory blob descriptor cache" environment=development go.version=go1.25.9 instance.id=01a048f7 service=registry version=3.1.1
192.168.65.1 - - [28/Aug/2026:15:23:00 +0000] "GET /v2/ HTTP/1.1" 200 2 "" "curl/8.7.1"
time="2026-08-28T15:23:00.6Z" level=info msg="Challenge established with upstream: https://registry-1.docker.io/v2/" environment=development http.request.method=GET http.request.uri=/v2/library/alpine/manifests/latest service=registry version=3.1.1
192.168.65.1 - - [28/Aug/2026:15:23:00 +0000] "GET /v2/library/alpine/manifests/latest HTTP/1.1" 200 9218 "" "curl/8.7.1"
192.168.65.1 - - [28/Aug/2026:15:23:01 +0000] "GET /v2/library/alpine/blobs/sha256:28bd5fe8b56d1bd048e5babf5b10710ebe0bae67db86916198a6eec434943f8b HTTP/1.1" 200 3401 "" "docker/28.0.0 go/go1.23.0 kernel/6.18.35"
192.168.65.1 - - [28/Aug/2026:15:23:01 +0000] "POST /v2/library/alpine/blobs/uploads/ HTTP/1.1" 405 78 "" "curl/8.7.1"
LOG
}

# What e2e-mirror-validate.sh alone leaves behind: its /v2/ check, its manifest
# fetch and its upload attempt, all from the curl probe pod. This is the exact
# state a Phase 4 session reaches before dispatching anything.
battery_only_log() {
	cat <<'LOG'
10.4.2.9 - - [28/Aug/2026:16:41:00 +0000] "GET /v2/ HTTP/1.1" 200 2 "" "curl/8.10.1"
10.4.2.9 - - [28/Aug/2026:16:41:01 +0000] "GET /v2/library/alpine/manifests/latest HTTP/1.1" 200 9218 "" "curl/8.10.1"
10.4.2.9 - - [28/Aug/2026:16:41:01 +0000] "POST /v2/library/alpine/blobs/uploads/ HTTP/1.1" 405 78 "" "curl/8.10.1"
LOG
}

# --- count_hits --------------------------------------------------------------

# Only the docker-agent blob fetch counts: the manifest GET and the upload POST
# beside it are the battery's curl, and the /v2/ root is the kubelet's.
check 'the measured log yields 1 content request, 1 served, 1 repository' \
	'1 1 1' "$(measured_log | count_hits)"

# The hazard this instrument is most exposed to, and the one a booked session
# pays for: the battery ran, the job did not, and the counts must still be zero.
check 'a battery-only log counts nothing' '0 0 0' "$(battery_only_log | count_hits)"
check 'and names no repository' '' "$(battery_only_log | hit_repositories)"

rc=0
out="$(printf 'mirror-docker-io %s\n' "$(battery_only_log | count_hits)" | grade_hit_counts)" || rc=$?
check 'so an instance only the battery touched still grades 1' 1 "${rc}"
check_contains 'and is reported as pulled through by nothing' \
	'FAIL mirror-docker-io: 0 content requests' "${out}"

check 'a log of nothing but /v2/ probes counts no content' \
	'0 0 0' "$(count_hits <<'LOG'
10.0.0.1 - - [28/Aug/2026:15:23:00 +0000] "GET /v2/ HTTP/1.1" 200 2 "" "kube-probe/1.35"
10.0.0.1 - - [28/Aug/2026:15:23:10 +0000] "GET /v2/ HTTP/1.1" 200 2 "" "kube-probe/1.35"
LOG
)"

# The §3.6 fsGroup shape: reached, and serving nothing.
check 'an instance answering 500 to every pull is content-but-unserved' \
	'2 0 1' "$(count_hits <<'LOG'
10.0.0.1 - - [28/Aug/2026:15:23:00 +0000] "GET /v2/ HTTP/1.1" 200 2 "" "kube-probe/1.35"
10.0.0.1 - - [28/Aug/2026:15:23:01 +0000] "GET /v2/library/alpine/manifests/latest HTTP/1.1" 500 78 "" "docker/28.0.0"
10.0.0.1 - - [28/Aug/2026:15:23:02 +0000] "GET /v2/library/alpine/manifests/3.20 HTTP/1.1" 500 78 "" "docker/28.0.0"
LOG
)"

# The three client agents the measured run actually produced (§3.11), so the
# exclusion cannot widen into the clients it is meant to keep.
check 'docker, helm and buildkit agents all count' '3 3 3' "$(count_hits <<'LOG'
10.0.0.1 - - [28/Aug/2026:15:23:01 +0000] "GET /v2/library/golang/manifests/1.26 HTTP/1.1" 200 1 "" "buildkit/v0.18.1"
10.0.0.1 - - [28/Aug/2026:15:23:02 +0000] "GET /v2/actions-gateway/charts/actions-gateway/manifests/1.2.0 HTTP/1.1" 200 1 "" "Helm/3.16.3"
10.0.0.1 - - [28/Aug/2026:15:23:03 +0000] "GET /v2/jetstack/cert-manager-controller/manifests/v1.20.2 HTTP/1.1" 200 1 "" "docker/28.0.0 go/go1.23.0"
LOG
)"

# A user-agent holding spaces is the ordinary case, not an exotic one — docker's
# own carries three. A parser reading the status by column position reports the
# wrong field on every real line.
check 'a multi-word user agent does not shift the status read' \
	'1 1 1' "$(count_hits <<'LOG'
10.0.0.1 - - [28/Aug/2026:15:23:01 +0000] "GET /v2/actions-gateway/gmc/manifests/v1.2.0 HTTP/1.1" 200 1 "" "docker/28.0.0 go/go1.23.0 kernel/6.18.35"
LOG
)"

# --- hit_repositories --------------------------------------------------------

check 'a multi-segment repository survives the tail strip' \
	'actions-gateway/charts/actions-gateway' "$(hit_repositories <<'LOG'
10.0.0.1 - - [28/Aug/2026:15:23:01 +0000] "GET /v2/actions-gateway/charts/actions-gateway/manifests/1.2.0 HTTP/1.1" 200 1 "" "Helm/3.16"
LOG
)"

check 'the /v2/ root names no repository' '' "$(hit_repositories <<'LOG'
10.0.0.1 - - [28/Aug/2026:15:23:00 +0000] "GET /v2/ HTTP/1.1" 200 2 "" "kube-probe/1.35"
LOG
)"

# --- grade_hit_counts --------------------------------------------------------

all_serving() {
	local instance
	for instance in "${MIRROR_INSTANCES[@]}"; do
		printf '%s 12 12 3\n' "${instance}"
	done
}

out="$(all_serving | grade_hit_counts)"
rc=0
all_serving | grade_hit_counts >/dev/null || rc=$?
check 'every instance serving grades 0' 0 "${rc}"
check 'five instances produce five lines' 5 "$(printf '%s\n' "${out}" | awk 'END { print NR }')"
check_contains 'a passing line carries the served/total counts' \
	'PASS mirror-docker-io: 12/12 content requests served, 3 distinct repositories' "${out}"

# The failure this instrument exists for: a client that ignored its wiring and
# reached its upstream instead, leaving its mirror with probes only.
rc=0
out="$(all_serving | awk '$1 == "mirror-gcr-io" { $2 = 0; $3 = 0; $4 = 0 } { print }' |
	grade_hit_counts)" || rc=$?
check 'one instance with no content grades 1' 1 "${rc}"
check_contains 'and names it as pulled through by nothing' \
	'FAIL mirror-gcr-io: 0 content requests' "${out}"
check_contains 'while its siblings still pass' 'PASS mirror-ghcr-io' "${out}"

# An instance that was reached and answered nothing is a different fault with a
# different remedy, so it gets its own reason line.
rc=0
out="$(all_serving | awk '$1 == "mirror-quay-io" { $3 = 0 } { print }' | grade_hit_counts)" || rc=$?
check 'an unserved instance grades 1' 1 "${rc}"
check_contains 'and says it answered nothing rather than that it was unused' \
	'FAIL mirror-quay-io: 12 content requests, none served' "${out}"

# The silent-instrument case: a log that could not be read reports no line at
# all, and the battery must not shrink to the four that did.
rc=0
out="$(all_serving | grep -v mirror-registry-k8s-io | grade_hit_counts)" || rc=$?
check 'an unreported instance grades 1' 1 "${rc}"
check_contains 'and is named as unread rather than as unused' \
	'FAIL mirror-registry-k8s-io: no log read' "${out}"
check 'the battery is still five lines' 5 "$(printf '%s\n' "${out}" | awk 'END { print NR }')"

rc=0
out="$(grade_hit_counts </dev/null)" || rc=$?
check 'an empty transcript grades 1' 1 "${rc}"
check 'an empty transcript still grades five instances' 5 \
	"$(printf '%s\n' "${out}" | grep -c '^FAIL' || true)"

# --- the log is read from the registry container, by name --------------------
#
# Each pod carries a second container now (the catalog-deny proxy), and an
# unqualified `kubectl logs` picks by position while writing its warning to the
# stderr these calls discard. A read that moved to the proxy would report zero
# content requests per instance, which grades as a job that never rode the
# mirror rather than as a broken read.

CALL_LOG="$(mktemp)"
trap 'rm -f "${CALL_LOG}"' EXIT
kubectl() {
	printf 'kubectl %s\n' "$*" >>"${CALL_LOG}"
	printf '%s\n' "${A_CLEAN_LOG}"
}

A_CLEAN_LOG='127.0.0.1 - - [28/Aug/2026:15:23:01 +0000] "GET /v2/library/alpine/manifests/latest HTTP/1.1" 200 9218 "" "docker/28.0.0"'
counts="$(collect_hit_counts)"
check "every instance is read" "${#MIRROR_INSTANCES[@]}" "$(grep -c '^kubectl logs ' "${CALL_LOG}")"
check "every read names the registry container" "${#MIRROR_INSTANCES[@]}" \
	"$(grep -c -- '--container registry' "${CALL_LOG}")"
check "the stubbed log still grades" "${#MIRROR_INSTANCES[@]}" "$(grep -c ' 1 1 1$' <<<"${counts}")"

if ((fails)); then
	echo "${fails} assertion(s) failed" >&2
	exit 1
fi
echo
echo "all e2e-mirror-hits.sh assertions passed"
