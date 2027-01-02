#!/usr/bin/env bash
# Print the newest stable Kubernetes patch release of one minor, as "vX.Y.Z",
# with no trailing newline. updatecli.d/dogfood-e2e-runner.yaml runs it as the
# source for KUBECTL_VERSION in scripts/dogfood/e2e-runner/Dockerfile.
#
# Usage: latest-kubectl-patch.sh <minor>   # e.g. 1.35
set -euo pipefail
shopt -s inherit_errexit

main() {
	local minor="${1:?usage: latest-kubectl-patch.sh <minor>   # e.g. 1.35}"
	if [[ ! "${minor}" =~ ^[0-9]+\.[0-9]+$ ]]; then
		echo "not a Kubernetes minor of the form X.Y: ${minor}" >&2
		return 1
	fi

	local url="https://dl.k8s.io/release/stable-${minor}.txt" version
	version="$(curl -fsSL --retry 5 --retry-all-errors --retry-delay 2 --max-time 60 "${url}")"
	if [[ ! "${version}" =~ ^v"${minor}"\.[0-9]+$ ]]; then
		echo "expected a v${minor}.Z release from ${url}, got: ${version:-nothing}" >&2
		return 1
	fi
	printf '%s' "${version}"
}

main "$@"
