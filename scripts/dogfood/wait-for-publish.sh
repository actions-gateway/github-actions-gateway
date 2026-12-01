#!/usr/bin/env bash
# wait-for-publish.sh — hold the CI release gate until the candidate's images
# have been published, and refuse to go on when the publish did not succeed.
#
#   REPO=owner/name scripts/dogfood/wait-for-publish.sh [--images] <rc-tag>
#
# Finds the run by the tag's name and commit and the push event. Exit 0 only
# on `success`; anything else, a wait that runs out included, exits 1.
# --images returns once every `publish (…)` image job has succeeded, without
# waiting for `chart-publish`; a red or cancelled image job, or a finished run
# with no succeeded image set, exits 1. A reader of the release's assets must
# run the plain form. Why the gate waits, and in two stages:
# docs/operations/release.md § "Validate the release candidate on dogfood".
#
# Env: REPO (required); WAIT_TIMEOUT seconds (default 2700); WAIT_INTERVAL
# seconds between polls (default 30).
set -euo pipefail
shopt -s inherit_errexit

images_only=0
if [[ "${1:-}" == "--images" ]]; then
	images_only=1
	shift
fi
[[ $# -eq 1 ]] || {
	echo "usage: REPO=owner/name $(basename "$0") [--images] <rc-tag>" >&2
	exit 2
}
tag="$1"
: "${REPO:?REPO must be set (owner/name)}"
timeout="${WAIT_TIMEOUT:-2700}"
interval="${WAIT_INTERVAL:-30}"
[[ "$timeout" =~ ^[0-9]+$ && "$interval" =~ ^[1-9][0-9]*$ ]] || {
	echo "wait-for-publish: WAIT_TIMEOUT and WAIT_INTERVAL must be whole seconds, interval at least 1" >&2
	exit 2
}

if ! sha="$(git rev-parse --verify --quiet "refs/tags/${tag}^{commit}")"; then
	echo "wait-for-publish: tag ${tag} is not in this checkout (fetch tags)" >&2
	exit 1
fi

# image_jobs_verdict <run-id> — print "success", "failed" or "pending" for the
# run's `publish (…)` matrix jobs; "pending" also covers none listed yet and a
# failed `gh run view`, since neither is a verdict.
image_jobs_verdict() {
	local jobs
	jobs="$(gh run view "$1" --repo "${REPO}" --json jobs 2>&1)" || {
		echo pending
		return 0
	}
	jq -r '[.jobs[] | select(.name | startswith("publish ("))] as $j
		| if ($j | length) == 0 then "pending"
		  elif any($j[]; .status == "completed" and .conclusion != "success") then "failed"
		  elif all($j[]; .status == "completed") then "success"
		  else "pending" end' <<<"${jobs}" 2>/dev/null || echo pending
}

polls=$((timeout / interval))
last="no publish run for ${tag} (${sha:0:7}) had appeared"
for ((i = 0; i <= polls; i++)); do
	if runs="$(gh run list --repo "${REPO}" --workflow publish.yml --event push \
		--commit "${sha}" --branch "${tag}" --limit 1 --json databaseId,status,conclusion,url 2>&1)"; then
		status="$(jq -r '.[0].status // "none"' <<<"${runs}")"
		conclusion="$(jq -r '.[0].conclusion // ""' <<<"${runs}")"
		url="$(jq -r '.[0].url // ""' <<<"${runs}")"
		if ((images_only)) && [[ "${status}" != none ]]; then
			case "$(image_jobs_verdict "$(jq -r '.[0].databaseId' <<<"${runs}")")" in
			success)
				echo "wait-for-publish: the images of ${tag} were published (${url})"
				exit 0
				;;
			failed)
				echo "::error::an image job in publish.yml for ${tag} did not succeed, so its images are missing or unsigned and the gate would deploy what it left: ${url}"
				exit 1
				;;
			esac
			if [[ "${status}" == completed ]]; then
				echo "::error::publish.yml for ${tag} concluded '${conclusion}' with no succeeded image jobs: ${url}"
				exit 1
			fi
			last="publish run ${url} was still ${status}, image jobs not all succeeded"
			echo "wait-for-publish: waiting (${i}/${polls}): ${last}"
			if ((i < polls)); then sleep "${interval}"; fi
			continue
		fi
		case "${status}" in
		completed)
			if [[ "${conclusion}" == "success" ]]; then
				echo "wait-for-publish: publish of ${tag} succeeded (${url})"
				exit 0
			fi
			echo "::error::publish.yml for ${tag} concluded '${conclusion}', so its images are missing or unsigned and the gate would deploy what it left: ${url}"
			exit 1
			;;
		none) last="no publish run for ${tag} (${sha:0:7}) had appeared" ;;
		*) last="publish run ${url} was still ${status}" ;;
		esac
	else
		last="gh run list failed: ${runs}"
	fi
	echo "wait-for-publish: waiting (${i}/${polls}): ${last}"
	if ((i < polls)); then sleep "${interval}"; fi
done
echo "::error::timed out after ${timeout}s waiting for publish.yml on ${tag}: ${last}"
exit 1
