#!/usr/bin/env bash
# bake-with-retry.sh — run `docker buildx bake` with bounded retries.
#
# The kind local registry (127.0.0.1:5000) occasionally resets a connection
# mid-push under the bake's parallel pushes, and buildx has no push retry of
# its own. A retry is cheap: the build layers are already in the buildkit
# cache after the first attempt, so it only re-pushes.
#
# Usage:
#   scripts/e2e/bake-with-retry.sh [docker buildx bake args...]
#
# Environment:
#   BAKE_RETRY_ATTEMPTS  — max bake attempts        (default: 3)
#   BAKE_RETRY_DELAY     — seconds between attempts  (default: 10)

set -euo pipefail
shopt -s inherit_errexit

attempts="${BAKE_RETRY_ATTEMPTS:-3}"
delay="${BAKE_RETRY_DELAY:-10}"

for (( attempt = 1; attempt <= attempts; attempt++ )); do
  if docker buildx bake "$@"; then
    exit 0
  fi
  if (( attempt < attempts )); then
    echo "docker buildx bake failed (attempt ${attempt}/${attempts}); retrying in ${delay}s" >&2
    sleep "${delay}"
  fi
done

echo "docker buildx bake failed after ${attempts} attempts" >&2
exit 1
