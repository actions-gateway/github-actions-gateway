#!/usr/bin/env bash
# prepull-manifest-images.sh — pre-pull the container images referenced by a
# pinned Kubernetes manifest into the runner's local Docker daemon, caching the
# result as a tarball so warm runs skip the registry entirely. The shared
# pre-pull half of the e2e image caching in docs/development/testing.md § The
# e2e workflows: kindnet and Calico; the `kind load` half stays with each
# consumer, where its placement differs.
#
# The image list is extracted from the manifest the consumer applies. On a
# cache hit the tar is loaded and nothing is fetched; the list is persisted
# beside it (images.txt), and so is the fetched manifest (manifest.yaml), so a
# consumer can kind-load and apply from the cache without a second fetch.
#
# manifest.yaml is written on a miss only, so a consumer reading it must key its
# actions/cache entry such that every entry was written by a version of this
# script that persists it: an older entry still hits, loads the tar and returns,
# and the consumer then fails on a missing path.
#
# Usage:
#   scripts/fetch/prepull-manifest-images.sh <name> <manifest-url> <cache-dir>
#
#   name         — friendly label used in log lines (e.g. cert-manager)
#   manifest-url — URL of the pinned manifest to read image refs from
#   cache-dir    — directory (an actions/cache path) holding images.tar,
#                  images.txt + manifest.yaml; created on a cache miss
#
# Environment:
#   PULL_RETRY_ATTEMPTS — forwarded to pull-image-with-retry.sh (default: 3)
#   PULL_RETRY_DELAY    — forwarded to pull-image-with-retry.sh (default: 15)
#   MANIFEST_FETCH_ATTEMPTS  — max manifest fetch attempts           (default: 6)
#   MANIFEST_FETCH_DELAY     — base seconds, doubled after each sleep (default: 5)
#   MANIFEST_FETCH_MAX_DELAY — cap on the doubled delay, before jitter
#                                                                   (default: 60)
#   MANIFEST_FETCH_TIMEOUT   — seconds one fetch may take; the manifests are
#                              well under 1 MB                      (default: 60)

set -euo pipefail
shopt -s inherit_errexit

name=${1:-}
url=${2:-}
dir=${3:-}
if [[ -z "${name}" || -z "${url}" || -z "${dir}" ]]; then
  echo "usage: $0 <name> <manifest-url> <cache-dir>" >&2
  exit 2
fi

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=scripts/lib/retry.sh
source "${script_dir}/../lib/retry.sh"
# shellcheck source=scripts/lib/bounded.sh
source "${script_dir}/../lib/bounded.sh"
tar="${dir}/images.tar"
list="${dir}/images.txt"
saved_manifest="${dir}/manifest.yaml"

# Cache hit: the tar and its extracted list are both present, so load and return
# without touching the network.
if [[ -f "${tar}" && -f "${list}" ]]; then
  echo "==> loading ${name} images from cache"
  docker load -i "${tar}"
  exit 0
fi

# Cache miss: fetch the pinned manifest and extract the image refs it names.
#
# The fetch retries on the exponential jittered schedule download-verified.sh
# uses, not curl's own --retry. A flat `--retry 5 --retry-delay 2` spent its
# whole budget in 12.7s of release-CDN 500s and killed the e2e lane before the
# cluster existed; this schedule spans 135-202s of backoff.
manifest="$(mktemp)"
trap 'rm -f "${manifest}"' EXIT

attempts="${MANIFEST_FETCH_ATTEMPTS:-6}"
delay="${MANIFEST_FETCH_DELAY:-5}"
max_delay="${MANIFEST_FETCH_MAX_DELAY:-60}"
rc=0
retry_backoff "${attempts}" "${delay}" "${max_delay}" "fetch of ${name} manifest" -- \
  run_bounded "${MANIFEST_FETCH_TIMEOUT:-60}" curl -fsSL -o "${manifest}" "${url}" || rc=$?
if (( rc != 0 )); then
  echo "failed to fetch ${name} manifest from ${url} after ${attempts} attempts" >&2
  exit "${rc}"
fi

mapfile -t images < <(awk '$1 == "image:" { gsub(/"/, "", $2); print $2 }' "${manifest}" | sort -u)
if (( ${#images[@]} == 0 )); then
  echo "no images found in ${name} manifest at ${url}" >&2
  exit 1
fi
echo "${name} images: ${images[*]}"

for img in "${images[@]}"; do
  PULL_RETRY_ATTEMPTS="${PULL_RETRY_ATTEMPTS:-3}" PULL_RETRY_DELAY="${PULL_RETRY_DELAY:-15}" \
    "${script_dir}/pull-image-with-retry.sh" "${img}"
done

# A pull can leave an image without its layer blobs when an image loaded earlier
# shares its layers, and `docker save` then writes a layerless archive that this
# cache would keep. Fetch them before saving.
"${script_dir}/backfill-image-content.sh" \
  "$(docker version --format '{{.Server.Os}}/{{.Server.Arch}}')" "${images[@]}"

mkdir -p "${dir}"
docker save -o "${tar}" "${images[@]}"
printf '%s\n' "${images[@]}" > "${list}"
cp "${manifest}" "${saved_manifest}"
