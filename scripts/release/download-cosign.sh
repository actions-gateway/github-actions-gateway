#!/usr/bin/env bash
#
# Download a pinned cosign release binary for the current platform and verify it
# against an in-repo pinned SHA256. cosign is a non-Go-vendored binary tool (its
# dependency tree is too large to vendor like the kubebuilder-ecosystem tools),
# so it is downloaded at a pinned version — the same pattern as the kubeconform
# and pinned-linter CI installs. Backs the Makefile's $(COSIGN) rule (which in
# turn backs `make verify-release`); the version pin lives there
# (COSIGN_VERSION).
#
# Integrity: GitHub release assets are mutable for an existing tag,
# so a raw download is not trustworthy on its own — and cosign is the sharpest
# case, since it is the binary that verifies release signatures. We therefore
# pin the expected SHA256 per (version, platform) below and fail closed if the
# downloaded bytes don't match, or if the requested version has no pinned digest
# (a deliberate gate: bumping COSIGN_VERSION must add the new digests here,
# mirroring the KIND_BINARY_SHA256 pin in e2e-test.yml). The publish pipeline
# obtains cosign via the SHA-pinned sigstore/cosign-installer action instead
# (which performs its own signature verification); this script covers the local
# verify path.
#
# Updating the pins on a version bump: updatecli.d/cosign.yaml does it weekly,
# rewriting the four lines below together with COSIGN_VERSION and publish.yml's
# cosign-release, from the release's sigstore-signed cosign_checksums.txt.
# By hand, the same source:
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
