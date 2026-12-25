#!/usr/bin/env bash
#
# download-verified.sh — download a pinned release asset with bounded retries
# and verify it against an expected SHA256 before it lands at the output path.
# The digest is a required argument and nothing skips the check; any nonzero
# curl exit is retried on an exponential, jittered, capped schedule. Both live
# here so the retry can never drift away from the verification. Why both:
# docs/development/testing.md § Pinned tool installs: always via
# `download-verified.sh`.
#
# Usage:
#   scripts/fetch/download-verified.sh <url> <sha256> <output-path>
#   scripts/fetch/download-verified.sh "$url" "$KUBECONFORM_SHA256" "$RUNNER_TEMP/kubeconform.tar.gz"
#
# Environment:
#   DOWNLOAD_RETRIES          — retries after the first attempt      (default: 5)
#   DOWNLOAD_RETRY_DELAY      — base seconds, doubled after each sleep
#                                                                   (default: 5)
#   DOWNLOAD_RETRY_MAX_DELAY  — cap on the doubled delay, before jitter
#                                                                  (default: 60)
#   DOWNLOAD_ATTEMPT_TIMEOUT  — seconds one attempt may take; 180 fetches the
#                               largest pinned asset (cosign, 148 MB) at
#                               0.8 MB/s                           (default: 180)

set -euo pipefail
shopt -s inherit_errexit

url="${1:-}"
want="${2:-}"
out="${3:-}"
if [[ -z "$url" || -z "$want" || -z "$out" ]]; then
	echo "usage: $0 <url> <sha256> <output-path>" >&2
	exit 2
fi

# Reject anything that is not a full SHA256 rather than letting a truncated or
# placeholder digest through to a comparison it would trivially fail (or, if it
# were ever compared as a prefix, trivially pass).
if [[ ! "$want" =~ ^[0-9a-fA-F]{64}$ ]]; then
	echo "expected a 64-hex-character SHA256, got: $want" >&2
	exit 2
fi

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=scripts/lib/retry.sh
source "${REPO_ROOT}/scripts/lib/retry.sh"
# shellcheck source=scripts/lib/bounded.sh
source "${REPO_ROOT}/scripts/lib/bounded.sh"

retries="${DOWNLOAD_RETRIES:-5}"
attempts=$((retries + 1))
delay="${DOWNLOAD_RETRY_DELAY:-5}"
max_delay="${DOWNLOAD_RETRY_MAX_DELAY:-60}"

# Portable SHA256: coreutils sha256sum on Linux/CI, shasum -a 256 on macOS.
sha256_of() {
	local f="$1"
	if command -v sha256sum > /dev/null 2>&1; then
		sha256sum "$f" | awk '{print $1}'
	else
		shasum -a 256 "$f" | awk '{print $1}'
	fi
}

# Download to a temp file and verify before moving into place, so a failed
# integrity check never leaves unverified bytes at the output path.
tmp="$(mktemp)"
trap 'rm -f "$tmp"' EXIT

echo "downloading $url"

# The schedule with the defaults is 5, 10, 20, 40, 60 seconds before jitter.
rc=0
retry_backoff "$attempts" "$delay" "$max_delay" "download of $url" -- \
	run_bounded "${DOWNLOAD_ATTEMPT_TIMEOUT:-180}" curl -fsSL -o "$tmp" "$url" || rc=$?
if ((rc != 0)); then
	echo "failed to download $url after $attempts attempts" >&2
	exit "$rc"
fi

# Hex digests are case-insensitive; compare in one case so an upper-case pin
# cannot read as a mismatch.
want="$(printf '%s' "$want" | tr '[:upper:]' '[:lower:]')"
got="$(sha256_of "$tmp")"
if [[ "$got" != "$want" ]]; then
	echo "SHA256 mismatch for $url:" >&2
	echo "  expected $want" >&2
	echo "  got      $got" >&2
	echo "refusing to write unverified bytes to $out" >&2
	exit 1
fi

out_dir="$(dirname "$out")"
[[ -d "$out_dir" ]] || mkdir -p "$out_dir"
mv "$tmp" "$out"
trap - EXIT
echo "verified $out against pinned SHA256 $want"
