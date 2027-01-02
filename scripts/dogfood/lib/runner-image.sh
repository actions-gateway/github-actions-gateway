# Checks on a dogfood worker image: GitHub still sends jobs to its runner, and
# the image is in the registry.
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

# require_published_image IMAGE — fail when ghcr.io/OWNER/NAME:TAG is not in the
# registry. Nothing reports a failed publish on main, and a worker pod on a
# missing image never starts, so its job stays queued.
#
# Only a 404 for the tag fails. Any other answer warns and passes, so a registry
# outage does not stop a bring-up. The lookup is anonymous.
require_published_image() {
	local image="$1" name tag token code
	if [[ ! "${image}" =~ ^ghcr\.io/([^:@]+):([^@]+)$ ]]; then
		echo "warning: ${image} is not a ghcr.io tag, so it was not looked up." >&2
		return 0
	fi
	name="${BASH_REMATCH[1]}"
	tag="${BASH_REMATCH[2]}"
	token="$(curl -fsS --max-time 20 "https://ghcr.io/token?service=ghcr.io&scope=repository:${name}:pull" | jq -er .token)" || {
		echo "warning: could not get a pull token, so ${image} was not looked up." >&2
		return 0
	}
	code="$(curl -sS --max-time 20 -o /dev/null -w '%{http_code}' --head \
		-H @<(printf 'Authorization: Bearer %s\n' "${token}") \
		-H 'Accept: application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.docker.distribution.manifest.v2+json' \
		"https://ghcr.io/v2/${name}/manifests/${tag}")" || code="no answer"
	case "${code}" in
		200) echo "${image} is published." ;;
		404)
			echo "error: ${image} is not published." >&2
			return 1
			;;
		*) echo "warning: could not look up ${image}: ${code}" >&2 ;;
	esac
}
