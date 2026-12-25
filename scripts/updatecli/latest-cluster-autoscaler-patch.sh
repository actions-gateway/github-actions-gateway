#!/usr/bin/env bash
# Print the newest published cluster-autoscaler patch release WITHIN the minor a
# given pin already names, as "vX.Y.Z", with no trailing newline.
#
# Used by updatecli (updatecli.d/cluster-autoscaler.yaml) as a shell source for
# CA_VERSION in scripts/e2e/autoscaler-cluster.sh. It resolves patches and
# nothing else, from the registry's tag list rather than GitHub release tags.
# Why both: docs/development/dependency-updates.md § The manifests.
#
# Usage: latest-cluster-autoscaler-patch.sh <current-pin>   # e.g. v1.36.1
set -euo pipefail
shopt -s inherit_errexit

# The OCI tag-list endpoint for the image scripts/e2e/autoscaler-cluster.sh installs.
CA_TAGS_URL='https://registry.k8s.io/v2/autoscaling/cluster-autoscaler/tags/list'

main() {
	local pin="${1:?usage: latest-cluster-autoscaler-patch.sh <current-pin>   # e.g. v1.36.1}"

	if [[ ! "${pin}" =~ ^v([0-9]+\.[0-9]+)\.[0-9]+$ ]]; then
		echo "not a cluster-autoscaler pin of the form vX.Y.Z: ${pin}" >&2
		return 1
	fi
	local minor="${BASH_REMATCH[1]}"

	# Assigned on its own line, not on the `local`, so a curl or jq failure keeps
	# its exit status and trips `set -e` instead of being masked by `local`'s.
	# --retry tolerates a transient registry.k8s.io redirector error.
	local tags
	tags="$(curl -fsSL --retry 5 --retry-all-errors --retry-delay 2 --max-time 60 "${CA_TAGS_URL}" | jq -r '.tags[]')"

	# grep -x anchors to a bare vX.Y.Z, which drops both the other minors and any
	# pre-release or suffixed tag (v1.36.3-beta.0). An empty result is a real
	# answer here — reported below — so it must not abort the pipeline.
	local newest
	newest="$(printf '%s\n' "${tags}" | { grep -xE "v${minor}\.[0-9]+" || true; } | sort -V | tail -1)"
	if [[ -z "${newest}" ]]; then
		echo "no published cluster-autoscaler ${minor}.x image tag at ${CA_TAGS_URL}" >&2
		return 1
	fi

	# Never move backwards. A yanked release or a listing that lost a tag would
	# otherwise "bump" the harness onto an older cluster-autoscaler than the one
	# already vetted. Emitting the pin unchanged makes updatecli see no diff and
	# open no PR, which is the correct no-op.
	printf '%s\n%s\n' "${pin}" "${newest}" | sort -V | tail -1 | tr -d '\n'
}

main "$@"
