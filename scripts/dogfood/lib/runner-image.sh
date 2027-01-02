# The check that GitHub still sends jobs to a dogfood worker image's runner.
# Source, don't execute. Needs REPO set, and gh authenticated as an admin of it.

# shellcheck shell=bash

# require_supported_runner_image IMAGE — fail when GitHub has stopped sending jobs
# to the actions/runner version IMAGE's tag names (X.Y.Z, with an optional -suffix).
# An expired runner connects and then waits with no error, so its jobs stay queued.
#
# An IMAGE that is empty, names no version, or cannot be looked up passes; the last
# two warn, so a token without admin access does not stop a bring-up.
require_supported_runner_image() {
	local image="$1" tag version answer expires now
	[[ -n "${image}" ]] || return 0
	tag="${image%%@*}"
	tag="${tag##*/}"
	if [[ ! "${tag}" =~ :v?([0-9]+\.[0-9]+\.[0-9]+)(-.*)?$ ]]; then
		echo "warning: ${image} names no actions/runner version, so its support date was not checked." >&2
		return 0
	fi
	version="${BASH_REMATCH[1]}"
	if ! answer="$(gh api "repos/${REPO}/actions/runners/deprecations/${version}" \
		--jq 'if has("runtime_deprecates_at") then .runtime_deprecates_at // "none" else error("no runtime_deprecates_at") end' 2>&1)"; then
		echo "warning: could not read when GitHub stops sending jobs to actions/runner ${version}: ${answer}" >&2
		return 0
	fi
	expires="${answer}"
	now="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
	if [[ "${expires}" == "none" ]]; then
		echo "GitHub has set no end date for actions/runner ${version} (${image})."
	elif [[ ! "${expires}" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9:]{8}Z$ ]]; then
		echo "warning: GitHub gave no readable end date for actions/runner ${version}: ${expires}" >&2
	elif [[ "${expires}" > "${now}" ]]; then
		echo "GitHub sends jobs to actions/runner ${version} until ${expires} (${image})."
	else
		echo "error: GitHub stopped sending jobs to actions/runner ${version} on ${expires}." >&2
		echo "  Workers on ${image} would start, connect and never receive a job." >&2
		return 1
	fi
}
