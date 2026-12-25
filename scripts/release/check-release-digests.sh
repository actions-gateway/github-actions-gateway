#!/usr/bin/env bash
# check-release-digests.sh — do the notes' image digests match what was published?
#
#   scripts/release/check-release-digests.sh vX.Y.Z [note.md]
#
# Exit 0 when every digest in the note matches the registry and is an index
# carrying both architectures, 1 on a mismatch, 2 on a usage error or a registry
# read that timed out.
# Why both are checked: docs/operations/release.md § 4. Record the published
# digests.
#
# Env:
#   REGISTRY_READ_TIMEOUT  Seconds one registry read may take (default 180). The
#                          first timeout ends the run.
set -euo pipefail
shopt -s inherit_errexit

usage() {
	cat >&2 <<-EOF
		usage: $(basename "$0") vX.Y.Z [note.md]

		  Compares the note's Container images digests against the registry, and
		  asserts each is a multi-arch index.
		  note.md defaults to docs/releases/vX.Y.Z.md; pass one to check a draft,
		  or to plant a known failure and confirm this reports it.
	EOF
	exit 2
}

[[ $# -ge 1 && $# -le 2 ]] || usage
[[ "$1" == -h || "$1" == --help ]] && usage

VERSION="$1"
REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
NOTE="${2:-${REPO_ROOT}/docs/releases/${VERSION}.md}"
# shellcheck source=scripts/lib/bounded.sh
source "${REPO_ROOT}/scripts/lib/bounded.sh"
REGISTRY_READ_TIMEOUT="${REGISTRY_READ_TIMEOUT:-180}"

[[ -f "$NOTE" ]] || {
	echo "check-release-digests: no release note at docs/releases/${VERSION}.md" >&2
	exit 2
}

# noted_digests FILE — "image<TAB>digest" for every pinned image in the note.
# Split out so the parsing half is exercised without a registry (see the test).
noted_digests() {
	grep -oE 'ghcr\.io/[^/]+/[a-z0-9-]+@sha256:[a-f0-9]{64}' "$1" |
		sort -u |
		awk -F'@' '{ n = split($1, p, "/"); print p[n] "\t" $2 }'
}

pairs="$(noted_digests "$NOTE")"
if [[ -z "$pairs" ]]; then
	echo "check-release-digests: ${VERSION} names no pinned images — has the Container images section been written?" >&2
	exit 1
fi

echo "check-release-digests: ${VERSION} ($(printf '%s\n' "$pairs" | grep -c .) image(s) pinned in the note)"

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

# inspect ARGS... — `docker buildx imagetools inspect` into $work/out, bounded.
# Returns its status, and ends the run on a timeout.
inspect() {
	local status=0
	run_bounded "$REGISTRY_READ_TIMEOUT" docker buildx imagetools inspect "$@" \
		>"$work/out" 2>"$work/err" || status=$?
	if ((status == 124)); then
		echo "check-release-digests: a registry read exceeded ${REGISTRY_READ_TIMEOUT}s; a hung Docker credential helper does this. Re-run after: $(docker_config_hint)" >&2
		exit 2
	fi
	return "$status"
}

bad=0
while IFS=$'\t' read -r image noted; do
	[[ -n "$image" ]] || continue
	ref="ghcr.io/actions-gateway/${image}:${VERSION}"

	if ! inspect "$ref" --raw; then
		printf '  %-9s ERROR — cannot inspect %s\n' "$image" "$ref" >&2
		bad=$((bad + 1))
		continue
	fi

	raw="$(<"$work/out")"
	live=""
	if inspect "$ref" --format '{{.Manifest.Digest}}'; then
		live="$(<"$work/out")"
	fi
	media="$(printf '%s' "$raw" | jq -r '.mediaType // ""')"
	arches="$(printf '%s' "$raw" |
		jq -r '[.manifests[]? | select(.platform.os == "linux") | .platform.architecture] | sort | join(",")')"

	if [[ "$noted" != "$live" ]]; then
		printf '  %-9s MISMATCH\n    note:     %s\n    registry: %s\n' "$image" "$noted" "$live" >&2
		bad=$((bad + 1))
		continue
	fi
	case "$media" in
	*index* | *manifest.list*) ;;
	*)
		printf '  %-9s NOT AN INDEX — mediaType %s (a per-arch digest pins one architecture)\n' \
			"$image" "$media" >&2
		bad=$((bad + 1))
		continue
		;;
	esac
	if [[ "$arches" != "amd64,arm64" ]]; then
		printf '  %-9s INCOMPLETE — index carries linux/[%s], want amd64 and arm64\n' "$image" "$arches" >&2
		bad=$((bad + 1))
		continue
	fi

	printf '  %-9s ok (index, linux/%s)\n' "$image" "${arches//,/ + linux\/}"
done <<<"$pairs"

if ((bad > 0)); then
	printf '\ncheck-release-digests: %d image(s) wrong in %s.\n' "$bad" "${NOTE#"${REPO_ROOT}"/}" >&2
	printf 'Immutability leaves the notes editable, so fix the file and re-publish with\n' >&2
	printf '  gh release edit %s --notes-file <(scripts/release/render-release-body.sh docs/releases/%s.md)\n' \
		"$VERSION" "$VERSION" >&2
	exit 1
fi
echo "check-release-digests: ok"
