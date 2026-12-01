#!/usr/bin/env bash
# prepull-image-cached.sh — pre-pull one pinned image into the runner's local
# Docker daemon, caching it as a tarball so warm runs skip the registry entirely,
# and expose it under a stable local tag. The single-image sibling of
# prepull-manifest-images.sh.
#
# The local tag exists because `docker load` cannot restore a manifest digest,
# so a digest-pinned ref never resolves from the cache (measured on Docker 29.6,
# containerd image store; the classic store behaves the same). The cold-path pull is
# still by the digest-pinned <image-ref>: docs/development/testing.md § Registry
# pulls: always via `pull-image-with-retry.sh`.
#
# Usage:
#   scripts/fetch/prepull-image-cached.sh <image-ref> <cache-dir> <local-tag>
#
#   image-ref  — the pinned upstream ref to pull (normally name:tag@sha256:...)
#   cache-dir  — directory (an actions/cache path) holding image.tar; created on
#                a cache miss
#   local-tag  — local-only tag the image is exposed under, for the consumer to
#                reference (e.g. local/buildkit:pinned)
#
# Environment:
#   PULL_RETRY_ATTEMPTS / PULL_RETRY_DELAY / PULL_RETRY_MAX_DELAY
#     — forwarded to pull-image-with-retry.sh, which owns the retry schedule.

set -euo pipefail
shopt -s inherit_errexit

image="${1:-}"
dir="${2:-}"
local_tag="${3:-}"
if [[ -z "${image}" || -z "${dir}" || -z "${local_tag}" ]]; then
  echo "usage: $0 <image-ref> <cache-dir> <local-tag>" >&2
  exit 2
fi

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
tar="${dir}/image.tar"

# Cache hit: load and return without touching the registry. The tag is verified
# rather than assumed — a tar written by an older call site, or a truncated
# restore, would otherwise leave the consumer to fail obscurely on a missing
# image. On any doubt, fall through to the cold path.
if [[ -f "${tar}" ]]; then
  echo "==> loading ${local_tag} from cache"
  if docker load -i "${tar}" && docker image inspect "${local_tag}" > /dev/null 2>&1; then
    exit 0
  fi
  echo "cached tar did not yield ${local_tag}; re-pulling ${image}" >&2
  rm -f "${tar}"
fi

# Cache miss. The pull is digest-verified by Docker and bounded by
# pull-image-with-retry.sh, so an unreachable registry fails here, clearly.
echo "==> pulling ${image}"
"${script_dir}/pull-image-with-retry.sh" "${image}"

docker tag "${image}" "${local_tag}"
mkdir -p "${dir}"
docker save -o "${tar}" "${local_tag}"
