#!/usr/bin/env bash
# Print one asset's SHA-256 from a release's published checksums file, with no
# trailing newline, for an updatecli shell source. Fails when the file does not
# list the asset exactly once, so a renamed asset cannot blank a pin.
#
# Usage: sha256-from-checksums.sh <checksums-url> <asset-name>
set -euo pipefail
shopt -s inherit_errexit

main() {
	local usage='usage: sha256-from-checksums.sh <checksums-url> <asset-name>'
	local url="${1:?$usage}" asset="${2:?$usage}"
	local sums sha
	sums="$(curl -fsSL --retry 5 --retry-all-errors --retry-delay 2 "$url")"
	# A leading "*" on the name is sha256sum's binary-mode marker.
	sha="$(awk -v asset="$asset" '{ sub(/^\*/, "", $2) } $2 == asset { print $1 }' <<<"$sums")"
	if [[ ! "$sha" =~ ^[0-9a-f]{64}$ ]]; then
		printf 'sha256-from-checksums: %s does not list %s exactly once\n' "$url" "$asset" >&2
		exit 1
	fi
	printf '%s' "$sha"
}

main "$@"
