#!/usr/bin/env bash
# Print the upstream SHA-256 of the syft linux/amd64 release tarball for a given
# syft version tag, with no trailing newline, read from the release's published
# checksums file.
#
# Used by updatecli (updatecli.d/syft.yaml) as a shell source so SYFT_SHA256 in
# scripts/ci/pins.env moves with SYFT_VERSION. syft names both the asset and the
# checksums file WITHOUT the leading "v" (tag v1.45.1 ->
# syft_1.45.1_linux_amd64.tar.gz in syft_1.45.1_checksums.txt), so it is stripped.
#
# Usage: syft-linux-amd64-sha256.sh <syft-version-tag>   # e.g. v1.45.1
set -euo pipefail
shopt -s inherit_errexit

main() {
  local version="${1:?usage: syft-linux-amd64-sha256.sh <syft-version-tag>}"
  local bare="${version#v}"
  local asset="syft_${bare}_linux_amd64.tar.gz"
  local url="https://github.com/anchore/syft/releases/download/${version}/syft_${bare}_checksums.txt"
  # The checksums file is one "<sha256>  <asset>" line per asset. Emit only the
  # hash field for our asset, with no trailing newline, so updatecli uses it
  # verbatim as the source value. --retry tolerates a transient releases-CDN
  # gateway error.
  curl -fsSL --retry 5 --retry-all-errors --retry-delay 2 --max-time 180 "${url}" \
    | awk -v asset="${asset}" '$2 == asset { printf "%s", $1 }'
}

main "$@"
