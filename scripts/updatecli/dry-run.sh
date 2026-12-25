#!/usr/bin/env bash
#
# Dry-run the updatecli manifests against this working tree: resolve every
# source, print the edit each target would make, and write nothing. A plain
# `updatecli diff` reads the target files from a fresh clone of main, so it
# cannot test an unmerged change. This drops the scm half of each manifest
# first, which also leaves nothing able to push or open a PR.
#
# Needs updatecli on PATH, a GitHub token for the release lookups, and
# `make cosign` for updatecli.d/cosign.yaml. See
# docs/development/dependency-updates.md § Running it locally.
#
# Usage: UPDATECLI_GITHUB_TOKEN="$(gh auth token)" dry-run.sh [manifest.yaml ...]
#        dry-run.sh --render-only DIR [manifest.yaml ...]
set -euo pipefail
shopt -s inherit_errexit

# strip_scm FILE — print FILE without its scms and actions blocks and without
# the scmid lines that name them.
strip_scm() {
	awk '
		/^[^[:space:]#]/ { drop = ($1 == "scms:" || $1 == "actions:") }
		!drop && $1 != "scmid:"
	' "$1"
}

main() {
	local render_only="" out
	if [[ "${1:-}" == --render-only ]]; then
		render_only=1
		out="${2:?usage: dry-run.sh --render-only DIR [manifest.yaml ...]}"
		shift 2
	fi

	cd "$(git rev-parse --show-toplevel)"
	local -a manifests=("$@")
	((${#manifests[@]})) || manifests=(updatecli.d/*.yaml)

	if [[ -z "$render_only" ]]; then
		command -v updatecli >/dev/null || {
			echo 'dry-run: updatecli is not on PATH; see docs/development/dependency-updates.md § Running it locally' >&2
			exit 1
		}
		out="$(mktemp -d)"
		# shellcheck disable=SC2064  # expand now: out is local to main
		trap "rm -rf '$out'" EXIT
	fi
	mkdir -p "$out"

	local manifest
	for manifest in "${manifests[@]}"; do
		strip_scm "$manifest" >"$out/$(basename "$manifest")"
	done
	[[ -n "$render_only" ]] || updatecli diff --config "$out"
}

main "$@"
