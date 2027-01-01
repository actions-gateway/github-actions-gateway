#!/usr/bin/env bash
# Check, build and publish the two dogfood runner images: dogfood-runner (a
# toolchain on the upstream actions-runner) and dogfood-e2e-runner, built on it.
# .github/workflows/dogfood-images.yml runs this; neither is a release artifact.
#
# Each tag is read from the file that consumes the image. A published tag is
# never rebuilt: an edit to a Dockerfile needs a new tag, and `check` fails
# without one. See docs/development/building.md § "Dogfood runner images".
#
# Usage: scripts/dogfood/runner-build.sh check|build|publish
#   check    the tags agree, and no published tag holds a different Dockerfile
#   build    check, then build and smoke-test both images locally
#   publish  check, then build, smoke-test and push each tag not yet published
#
# Requires docker with buildx, and jq; `publish` also needs a `docker login ghcr.io`.
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
# shellcheck source=scripts/lib/common.sh
source "${REPO_ROOT}/scripts/lib/common.sh"

readonly REGISTRY="ghcr.io/actions-gateway"
readonly BASE_DIR="${REPO_ROOT}/scripts/dogfood/runner"
readonly E2E_DIR="${REPO_ROOT}/scripts/dogfood/e2e-runner"
readonly OVERLAYS="${REPO_ROOT}/deploy/dogfood-e2e/overlays"
# Records which Dockerfile a published tag was built from.
readonly HASH_LABEL="com.actions-gateway.dockerfile-hash"

die() {
	echo "error: $*" >&2
	exit 1
}

# only_tag PREFIX FILE... — the one tag that follows PREFIX in every FILE.
# Dies when a file has none, or when two differ.
only_tag() {
	local prefix="$1" file found tag=""
	shift
	for file in "$@"; do
		found="$(awk -v p="${prefix}" '
			/^[[:space:]]*#/ { next }
			{ i = index($0, p); if (i) { t = substr($0, i + length(p)); sub(/[@[:space:]].*/, "", t); print t } }
		' "${file}")"
		[[ -n "${found}" && "${found}" != *$'\n'* ]] || die "expected one ${prefix}<tag> in ${file#"${REPO_ROOT}"/}, found: ${found:-none}"
		[[ -z "${tag}" || "${tag}" == "${found}" ]] || die "${file#"${REPO_ROOT}"/} names ${prefix}${found}, but another file names :${tag}"
		tag="${found}"
	done
	echo "${tag}"
}

# dockerfile_hash DIR — the Dockerfile's hash without comment lines. That leaves
# out `# syntax=`: a new BuildKit frontend alone takes effect at the next tag.
dockerfile_hash() {
	awk '!/^[[:space:]]*#/' "$1/Dockerfile" | git hash-object --stdin
}

# published_hash REF — the recorded hash, "unlabelled" for an image without one,
# or "absent". Any other registry failure is fatal. The match names the ref
# because buildx also says "not found" of a published tag's missing contents.
published_hash() {
	local ref="$1" out
	if out="$(docker buildx imagetools inspect "${ref}" --format '{{json .Image}}' 2>&1)"; then
		jq -er --arg k "${HASH_LABEL}" '.config | (.Labels[$k]? // "unlabelled")' <<<"${out}" ||
			die "could not read the labels of ${ref}"
	elif [[ "${out}" == *"${ref}: not found"* ]]; then
		echo "absent"
	else
		die "could not look up ${ref}: ${out}"
	fi
}

# image_state DIR REF — "absent" or "published". Dies when the tag holds an
# image built from a different Dockerfile.
image_state() {
	local dir="$1" ref="$2" have want
	have="$(published_hash "${ref}")"
	want="$(dockerfile_hash "${dir}")"
	case "${have}" in
		absent) echo "absent" ;;
		"${want}") echo "published" ;;
		*)
			die "${ref} is already published from a different Dockerfile (${have}, not ${want})." \
				"Give ${dir#"${REPO_ROOT}"/}/Dockerfile a new tag: the next -<n> in the file that names it."
			;;
	esac
}

# build_image DIR REF VERSION — build into the local image store and require the
# runner inside to report VERSION.
build_image() {
	local dir="$1" ref="$2" version="$3" hash reported
	hash="$(dockerfile_hash "${dir}")"
	echo "Building ${ref}..."
	# The source label replaces the one inherited from the upstream runner, which
	# names actions/runner as the package's repository.
	docker buildx build --platform linux/amd64 --load \
		--label "${HASH_LABEL}=${hash}" \
		--label "org.opencontainers.image.source=https://github.com/actions-gateway/github-actions-gateway" \
		--tag "${ref}" "${dir}"
	reported="$(docker run --rm --platform linux/amd64 \
		--entrypoint /home/runner/bin/Runner.Listener "${ref}" --version)"
	grep -qxF "${version}" <<<"${reported}" || die "${ref} does not report runner ${version}: ${reported}"
	echo "${ref} reports runner ${version}"
}

main() {
	local mode="${1:-}"
	case "${mode}" in
		check | build | publish) ;;
		*) die "usage: runner-build.sh check|build|publish" ;;
	esac
	require_cmd docker "https://docs.docker.com/get-docker/"
	require_cmd jq "https://jqlang.org/download/"

	local version base_tag e2e_tag
	version="$(only_tag "ghcr.io/actions/actions-runner:" "${BASE_DIR}/Dockerfile")"
	base_tag="$(only_tag "${REGISTRY}/dogfood-runner:" "${E2E_DIR}/Dockerfile")"
	e2e_tag="$(only_tag "${REGISTRY}/dogfood-e2e-runner:" \
		"${OVERLAYS}/dind/kustomization.yaml" "${OVERLAYS}/kata/kustomization.yaml")"
	[[ "${base_tag%%-*}" == "${version}" ]] ||
		die "scripts/dogfood/runner/Dockerfile is on runner ${version}, but e2e-runner/Dockerfile builds on dogfood-runner:${base_tag}"
	[[ "${e2e_tag%%-*}" == "${version}" ]] ||
		die "scripts/dogfood/runner/Dockerfile is on runner ${version}, but the e2e overlays pin dogfood-e2e-runner:${e2e_tag}"

	local base_ref="${REGISTRY}/dogfood-runner:${base_tag}"
	local e2e_ref="${REGISTRY}/dogfood-e2e-runner:${e2e_tag}"
	local base_state e2e_state
	base_state="$(image_state "${BASE_DIR}" "${base_ref}")"
	e2e_state="$(image_state "${E2E_DIR}" "${e2e_ref}")"
	echo "${base_ref}: ${base_state}"
	echo "${e2e_ref}: ${e2e_state}"

	case "${mode}" in
		build)
			build_image "${BASE_DIR}" "${base_ref}" "${version}"
			build_image "${E2E_DIR}" "${e2e_ref}" "${version}"
			;;
		publish)
			if [[ "${base_state}" == "absent" ]]; then
				build_image "${BASE_DIR}" "${base_ref}" "${version}"
				docker push "${base_ref}"
			fi
			if [[ "${e2e_state}" == "absent" ]]; then
				build_image "${E2E_DIR}" "${e2e_ref}" "${version}"
				docker push "${e2e_ref}"
			fi
			;;
	esac
}

main "$@"
