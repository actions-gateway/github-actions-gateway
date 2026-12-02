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
		"v3.1.6 darwin-amd64") echo "a91eebd5824c1d40a2f3fb730a65f470ec0acf99e5c63dc7b79c322eeb9b5549" ;;
		"v3.1.6 darwin-arm64") echo "0ce6045c42e9f21427b3a8b70d54b130ca35cdd88a38358cc303fc6fec7366ba" ;;
		"v3.1.6 linux-amd64") echo "318a99ade4156a0c4113aa983b46c0a0830fa7896a096c63121ee47b610a94c6" ;;
		"v3.1.6 linux-arm64") echo "bbb2ebc765f483cf9fac42da8763dddc2b55b350ee12ea0c44a520a6d6d52334" ;;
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
