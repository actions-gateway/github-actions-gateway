#!/usr/bin/env bash
# kind-load-image.sh — load registry-pulled images onto a kind cluster's nodes.
#
# Exports and loads only the daemon's own platform (`docker save --platform`),
# falling back to plain `kind load docker-image` where `save` has no --platform,
# and retries a save once after backfill-image-content.sh fetches missing layer
# blobs. Why: docs/development/kind-iteration.md § "`kind load` fails on a
# multi-arch pull under the containerd image store".
#
# Usage:
#   scripts/e2e/kind-load-image.sh <cluster> <image-ref>...

set -euo pipefail
shopt -s inherit_errexit

if (( $# < 2 )); then
  echo "usage: $0 <cluster> <image-ref>..." >&2
  exit 2
fi
cluster="$1"
shift

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
platform="$(docker version --format '{{.Server.Os}}/{{.Server.Arch}}')"
work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT

for img in "$@"; do
  echo "==> loading ${img} (${platform}) onto kind cluster ${cluster}"
  archive="${work}/image.tar"
  if docker save --platform "${platform}" -o "${archive}" "${img}" 2>"${work}/save.err"; then
    kind load image-archive --name "${cluster}" "${archive}"
  elif grep -q 'unknown flag: --platform' "${work}/save.err"; then
    kind load docker-image --name "${cluster}" "${img}"
  elif grep -q 'does not provide the specified platform' "${work}/save.err"; then
    "${script_dir}/../fetch/backfill-image-content.sh" "${platform}" "${img}"
    docker save --platform "${platform}" -o "${archive}" "${img}"
    kind load image-archive --name "${cluster}" "${archive}"
  else
    cat "${work}/save.err" >&2
    exit 1
  fi
  rm -f "${archive}"
done
