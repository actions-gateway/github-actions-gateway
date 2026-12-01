#!/usr/bin/env bash
#
# Download a pinned cosign release binary for the current platform and verify it
# against the SHA256 pinned below per (version, platform). Fails closed on a
# mismatch, and on a version with no pinned digest. cosign is downloaded, not
# vendored like the kubebuilder-ecosystem tools, because its dependency tree is
# too large to vendor. Backs the Makefile's $(COSIGN) rule, where the version
# pin lives (COSIGN_VERSION).
#
# Why the bytes are pinned, and how the pins move on a version bump:
# docs/operations/release.md § Build inputs and the signer binary are
# integrity-checked. By hand, from the release's sigstore-signed
# cosign_checksums.txt, whose signature updatecli.d/cosign.yaml verifies before
# reading it and this plain fetch does not:
#   curl -fsSL https://github.com/sigstore/cosign/releases/download/<ver>/cosign_checksums.txt
#
# COSIGN_COMPAT_VERSION in scripts/ci/pins.env names one more version, the
# cosign v2 verifier `make verify-release-compat` uses; its digests live there.
#
# Usage: scripts/release/download-cosign.sh <output-path> <version>
set -euo pipefail
shopt -s inherit_errexit

out="${1:-}"
version="${2:-}"
if [[ -z "$out" || -z "$version" ]]; then
	echo "usage: $0 <output-path> <version>" >&2
	exit 2
fi

# Pinned SHA256 digests of the official cosign release binaries, keyed by
# "<version> <os>-<arch>". Add a block when bumping COSIGN_VERSION.
#
# One line per platform, single-spaced: updatecli.d/cosign.yaml rewrites each
# with one regexp per platform, and aligning the digests would need a different
# pattern per row for no reader's benefit.
expected_sha256() {
	local key="$1"
	case "$key" in
		"v3.1.4 darwin-amd64") echo "9d1e4abe2b6be279ed0d2ff706fde1ccd738747c834e3e6d44039c238867334f" ;;
		"v3.1.4 darwin-arm64") echo "9f9b8cd557cf2e5b3df3373a00baa005a86b02391e3e06dd0ce37b3a1533d3a4" ;;
		"v3.1.4 linux-amd64") echo "424e2c97d0b45fd7a6b608a87f090f35633f4c23ece5f092d48bba11aaf4bbfa" ;;
		"v3.1.4 linux-arm64") echo "ade83b7aac62e131cacfe96d958948b2150cc9efec46a570a2649b8e27dedad2" ;;
		*) return 1 ;;
	esac
}

os="$(uname -s | tr '[:upper:]' '[:lower:]')"
arch="$(uname -m)"
case "$arch" in
	aarch64|arm64) arch=arm64 ;;
	x86_64|amd64) arch=amd64 ;;
	*) echo "unsupported arch $arch" >&2; exit 1 ;;
esac

platform="$os-$arch"

# The compat verifier is pinned in pins.env rather than above, so the
# weekly updatecli rewrite of those four lines never moves it.
compat_sha256() {
	local pins key
	pins="$(dirname "$0")/../ci/pins.env"
	[[ "$(awk -F= '$1 == "COSIGN_COMPAT_VERSION" {print $2}' "$pins")" == "$version" ]] || return 1
	key="COSIGN_COMPAT_$(tr '[:lower:]-' '[:upper:]_' <<<"$platform")_SHA256"
	awk -F= -v k="$key" '$1 == k {print $2}' "$pins"
}

want="$(expected_sha256 "$version $platform" || compat_sha256 || true)"
if [[ -z "$want" ]]; then
	echo "no pinned SHA256 for cosign $version ($platform); add it to $0 before bumping COSIGN_VERSION" >&2
	exit 1
fi

url="https://github.com/sigstore/cosign/releases/download/$version/cosign-$platform"
echo "downloading cosign $version ($platform)"

# download-verified.sh owns the retry-and-verify half: it retries a transient
# releases-CDN denial (including a 403, which curl's plain --retry does not
# cover), and only writes $out once the bytes match $want, so a failed
# integrity check never leaves an unverified binary at the output path.
"$(dirname "$0")/../fetch/download-verified.sh" "$url" "$want" "$out"

chmod +x "$out"
echo "verified cosign $version ($platform) against pinned SHA256"
