#!/usr/bin/env bash
# Print the tag the dogfood e2e runner image needs once its Dockerfile pins the
# given Helm and kubectl: the overlays' current tag when it already does, else
# that tag with its -<n> raised by one. No trailing newline.
# updatecli.d/dogfood-e2e-runner.yaml runs it from the repo root.
#
# Usage: next-e2e-runner-tag.sh <helm-version> <kubectl-version>
set -euo pipefail
shopt -s inherit_errexit

readonly DOCKERFILE="scripts/dogfood/e2e-runner/Dockerfile"
readonly OVERLAYS="deploy/dogfood-e2e/overlays"

# only_value PREFIX FILE — what follows PREFIX on the one line of FILE whose
# text, or whose YAML `value:`, starts with it.
only_value() {
	local prefix="$1" file="$2" found
	found="$(awk -v p="${prefix}" '
		{ sub(/^[[:space:]]*(value:[[:space:]]*)?/, "") }
		index($0, p) == 1 { print substr($0, length(p) + 1) }
	' "${file}")"
	if [[ -z "${found}" || "${found}" == *$'\n'* ]]; then
		echo "expected one ${prefix}<value> in ${file}, found: ${found:-none}" >&2
		return 1
	fi
	printf '%s' "${found}"
}

main() {
	local usage='usage: next-e2e-runner-tag.sh <helm-version> <kubectl-version>'
	local helm="${1:?${usage}}" kubectl="${2:?${usage}}"
	local image="ghcr.io/actions-gateway/dogfood-e2e-runner:"
	local overlay tag current="" first="" helm_pin kubectl_pin

	for overlay in "${OVERLAYS}"/*/; do
		overlay="$(basename "${overlay}")"
		tag="$(only_value "${image}" "${OVERLAYS}/${overlay}/kustomization.yaml")"
		if [[ -n "${current}" && "${tag}" != "${current}" ]]; then
			echo "the e2e overlays name different tags: ${first} ${current}, ${overlay} ${tag}" >&2
			return 1
		fi
		first="${first:-${overlay}}"
		current="${tag}"
	done
	if [[ ! "${current}" =~ ^([0-9]+\.[0-9]+\.[0-9]+)-([0-9]+)$ ]]; then
		echo "not a tag of the form <runner version>-<n>: ${current:-none}" >&2
		return 1
	fi
	local runner="${BASH_REMATCH[1]}" n="${BASH_REMATCH[2]}"

	helm_pin="$(only_value "ARG HELM_VERSION=" "${DOCKERFILE}")"
	kubectl_pin="$(only_value "ARG KUBECTL_VERSION=" "${DOCKERFILE}")"
	if [[ "${helm_pin}" != "${helm}" || "${kubectl_pin}" != "${kubectl}" ]]; then
		n=$((10#${n} + 1))
	fi
	printf '%s-%s' "${runner}" "${n}"
}

main "$@"
