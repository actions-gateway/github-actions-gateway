#!/usr/bin/env bash
#
# Unit tests for scripts/dogfood/lib/runner-image.sh. gh and curl are stubbed.
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
# shellcheck source=scripts/dogfood/lib/runner-image.sh
source "${REPO_ROOT}/scripts/dogfood/lib/runner-image.sh"

WORKDIR="$(mktemp -d)"
trap 'rm -rf "${WORKDIR}"' EXIT

REPO=octo/repo
GH_LOG="${WORKDIR}/gh.log"
GH_ANSWER=""
GH_RC=0
fails=0

# Applies the caller's real --jq filter to GH_ANSWER, as gh would.
gh() {
	printf '%s\n' "$2" >>"${GH_LOG}"
	if ((GH_RC)); then
		echo "HTTP 403" >&2
		return "${GH_RC}"
	fi
	jq -r "$4" <<<"${GH_ANSWER}"
}

# run NAME WANT_RC WANT_OUTPUT WANT_PATH IMAGE — WANT_PATH "" means no lookup.
run() {
	local name="$1" want_rc="$2" want_out="$3" want_path="$4" image="$5" out rc=0
	: >"${GH_LOG}"
	out="$(require_supported_runner_image "${image}" 2>&1)" || rc=$?
	if ((rc == want_rc)) && [[ "${out}" == *"${want_out}"* && "$(<"${GH_LOG}")" == "${want_path}" ]]; then
		echo "ok   ${name}"
	else
		echo "FAIL ${name}: rc=${rc} (want ${want_rc}), path='$(<"${GH_LOG}")' (want '${want_path}'), output: ${out}" >&2
		fails=$((fails + 1))
	fi
}

echo "scripts/dogfood/runner-image-test.sh"
readonly LOOKUP="repos/octo/repo/actions/runners/deprecations"

GH_ANSWER='{"runtime_deprecates_at":"2020-01-01T00:00:00Z"}'
run expired-fails 1 "stopped sending jobs to actions/runner 2.337.0 on 2020-01-01" "${LOOKUP}/2.337.0" ghcr.io/x/runner:2.337.0
run suffix-and-digest 1 "2.338.2" "${LOOKUP}/2.338.2" "registry:5000/x/runner:v2.338.2-1@sha256:abc"
run empty-image-passes 0 "" "" ""
run unversioned-tag-warns 0 "names no actions/runner version" "" ghcr.io/x/runner:latest
run digest-only-warns 0 "names no actions/runner version" "" registry:5000/x/runner@sha256:abc

GH_ANSWER='{"runtime_deprecates_at":"2999-01-01T00:00:00Z"}'
run future-date-passes 0 "until 2999-01-01" "${LOOKUP}/2.338.0" ghcr.io/x/runner:2.338.0
GH_ANSWER='{"runtime_deprecates_at":null}'
run no-date-passes 0 "no end date" "${LOOKUP}/2.339.1" ghcr.io/x/runner:2.339.1

GH_ANSWER='{}'
run missing-field-warns 0 "warning: could not read" "${LOOKUP}/2.339.1" ghcr.io/x/runner:2.339.1
GH_ANSWER='{"runtime_deprecates_at":"soon"}'
run unreadable-date-warns 0 "no readable end date" "${LOOKUP}/2.339.1" ghcr.io/x/runner:2.339.1
GH_RC=1
run failed-lookup-warns 0 "HTTP 403" "${LOOKUP}/2.337.0" ghcr.io/x/runner:2.337.0

# curl serves the token endpoint from CURL_TOKEN ("" fails) and the manifest's
# status from CURL_CODE ("" fails), and logs each URL. A manifest request without
# the token gets 401, as from GHCR, and one that is not a HEAD gets 405.
CURL_TOKEN='{"token":"t"}'
CURL_CODE=200
CURL_LOG="${WORKDIR}/curl.log"
curl() {
	local url="${*: -1}" answer arg sent=""
	printf '%s\n' "${url}" >>"${CURL_LOG}"
	case "${url}" in
	https://ghcr.io/token*) answer="${CURL_TOKEN}" ;;
	*)
		answer="${CURL_CODE}"
		for arg in "$@"; do
			[[ "${arg}" != @* ]] || sent+="$(<"${arg#@}")"
		done
		[[ "${sent}" == "Authorization: Bearer t" ]] || answer=401
		[[ " $* " == *" --head "* ]] || answer=405
		;;
	esac
	[[ -n "${answer}" ]] || return 7
	printf '%s' "${answer}"
}

# run_published NAME WANT_RC WANT_OUTPUT IMAGE WANT_URL — WANT_URL is the last one
# asked for, "" for no lookup.
run_published() {
	local name="$1" want_rc="$2" want_out="$3" image="$4" want_url="$5" out rc=0 got_url
	: >"${CURL_LOG}"
	out="$(require_published_image "${image}" 2>&1)" || rc=$?
	got_url="$(tail -n 1 "${CURL_LOG}")"
	if ((rc == want_rc)) && [[ "${out}" == *"${want_out}"* && "${got_url}" == "${want_url}" ]]; then
		echo "ok   ${name}"
	else
		echo "FAIL ${name}: rc=${rc} (want ${want_rc}), url='${got_url}' (want '${want_url}'), output: ${out}" >&2
		fails=$((fails + 1))
	fi
}

readonly IMAGE=ghcr.io/x/runner:2.339.1-2
readonly MANIFEST=https://ghcr.io/v2/x/runner/manifests/2.339.1-2
run_published published-passes 0 "is published" "${IMAGE}" "${MANIFEST}"
CURL_CODE=404
run_published missing-tag-fails 1 "error: ${IMAGE} is not published" "${IMAGE}" "${MANIFEST}"
CURL_CODE=503
run_published registry-error-warns 0 "warning: could not look up ${IMAGE}: 503" "${IMAGE}" "${MANIFEST}"
CURL_CODE=""
run_published no-answer-warns 0 "warning: could not look up ${IMAGE}: no answer" "${IMAGE}" "${MANIFEST}"
CURL_CODE=404
CURL_TOKEN=""
run_published no-token-warns 0 "warning: could not get a pull token" "${IMAGE}" \
	"https://ghcr.io/token?service=ghcr.io&scope=repository:x/runner:pull"
run_published other-registry-warns 0 "is not a ghcr.io tag" registry:5000/x/runner:1 ""

if ((fails > 0)); then
	echo "${fails} failure(s)" >&2
	exit 1
fi
echo "all runner-image.sh tests passed"
