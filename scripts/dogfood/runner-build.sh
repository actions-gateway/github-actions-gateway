#!/usr/bin/env bash
# Build and push the build-capable dogfood runner image.
#
# A dev convenience, NOT part of the signed release pipeline: the bare upstream
# actions-runner the AGC gap-fills by default has no make or C toolchain, so
# this repo's own make-based CI needs a runner image that carries them
# (scripts/dogfood/runner/Dockerfile). The wrapper is still injected on top at
# provision time.
#
# Pushes to ghcr.io/actions-gateway/dogfood-runner; scripts/dogfood/setup.sh
# sets it as the RunnerTemplate's workerImage when DOGFOOD_RUNNER_IMAGE is
# exported. Single-arch linux/amd64, which is what the dogfood workers pool is.
#
# Usage:
#   scripts/dogfood/runner-build.sh                 # build + push :<runner-version>
#   IMAGE_TAG=test scripts/dogfood/runner-build.sh  # override the tag
#
# Requires: docker (with buildx), gh (authenticated; supplies the GHCR token).
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
# shellcheck source=scripts/lib/common.sh
source "${REPO_ROOT}/scripts/lib/common.sh"

readonly IMAGE_REPO="${IMAGE_REPO:-ghcr.io/actions-gateway/dogfood-runner}"
readonly DOCKERFILE="${REPO_ROOT}/scripts/dogfood/runner/Dockerfile"

# Derive the default tag from the runner version the Dockerfile is pinned to, so
# the published tag tracks the base it was built from.
runner_version() {
	awk -F: '/^FROM ghcr.io\/actions\/actions-runner:/ { split($2, a, "@"); print a[1] }' "${DOCKERFILE}"
}

main() {
	require_cmd docker "https://docs.docker.com/get-docker/"
	require_cmd gh "https://cli.github.com/"

	local tag
	tag="${IMAGE_TAG:-$(runner_version)}"
	if [[ -z "${tag}" ]]; then
		echo "could not derive runner version from ${DOCKERFILE}" >&2
		exit 1
	fi
	local ref="${IMAGE_REPO}:${tag}"

	echo "Logging in to ghcr.io with the gh token..."
	gh auth token | docker login ghcr.io -u "$(gh api user --jq .login)" --password-stdin

	echo "Building and pushing ${ref} (linux/amd64)..."
	docker buildx build \
		--platform linux/amd64 \
		--file "${DOCKERFILE}" \
		--tag "${ref}" \
		--push \
		"${REPO_ROOT}/scripts/dogfood/runner"

	echo
	echo "Pushed ${ref}"
	echo "Digest:"
	docker buildx imagetools inspect "${ref}" --format '{{json .Manifest.Digest}}'
	echo
	echo "Set it as the dogfood worker image and re-apply the tenant objects:"
	echo "  DOGFOOD_RUNNER_IMAGE=${ref} scripts/dogfood/setup.sh"
}

main "$@"
