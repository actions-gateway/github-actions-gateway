#!/usr/bin/env bash
# pull-image-with-retry.sh — `docker pull` an image with bounded retries, on an
# exponential, jittered, capped backoff. Why that schedule:
# docs/development/testing.md § Registry pulls: always via
# `pull-image-with-retry.sh`.
#
# It is also the registry-mirror chokepoint. When REGISTRY_MIRRORS maps the
# ref's registry (see scripts/lib/registry-mirror.sh), the pull is made against
# the mirror, the image is re-tagged to the ref the caller asked for and the
# mirror tag dropped, so the daemon is left as a direct pull would have left it.
# With no map configured nothing is rewritten.
#
# Usage:
#   scripts/fetch/pull-image-with-retry.sh <image-ref>
#
# Environment:
#   PULL_RETRY_ATTEMPTS   — max pull attempts                       (default: 6)
#   PULL_RETRY_DELAY      — base seconds, doubled after each sleep  (default: 5)
#   PULL_RETRY_MAX_DELAY  — cap on the doubled delay, before jitter (default: 60)
#   PULL_ATTEMPT_TIMEOUT  — seconds one pull may take; 600 pulls the largest
#                           image the lanes use (the kind node, 375 MB
#                           compressed) at 0.6 MB/s                 (default: 600)
#   REGISTRY_MIRRORS      — <upstream>=<mirror> map; unset means pull direct

set -euo pipefail
shopt -s inherit_errexit

image="${1:-}"
if [[ -z "${image}" ]]; then
  echo "usage: $0 <image-ref>" >&2
  exit 2
fi

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source=scripts/lib/registry-mirror.sh
source "${REPO_ROOT}/scripts/lib/registry-mirror.sh"
# shellcheck source=scripts/lib/retry.sh
source "${REPO_ROOT}/scripts/lib/retry.sh"
# shellcheck source=scripts/lib/bounded.sh
source "${REPO_ROOT}/scripts/lib/bounded.sh"

# What is actually pulled. Identical to ${image} unless a mirror applies.
pull_ref="$(mirror_rewrite "${image}")"
if [[ "${pull_ref}" != "${image}" ]]; then
  echo "pulling ${image} via the registry mirror at ${pull_ref%%/*}" >&2
fi

attempts="${PULL_RETRY_ATTEMPTS:-6}"
delay="${PULL_RETRY_DELAY:-5}"
max_delay="${PULL_RETRY_MAX_DELAY:-60}"

# The schedule with the defaults is 5, 10, 20, 40, 60 seconds before jitter.
if retry_backoff "${attempts}" "${delay}" "${max_delay}" "pull of ${pull_ref}" -- \
  run_bounded "${PULL_ATTEMPT_TIMEOUT:-600}" docker pull "${pull_ref}"; then
  if [[ "${pull_ref}" != "${image}" ]]; then
    # Restore the caller's own reference and remove the mirror's, so nothing
    # downstream has to know a mirror was involved.
    docker tag "${pull_ref}" "${image}"
    docker rmi "${pull_ref}" >/dev/null
  fi
  exit 0
fi

echo "failed to pull ${pull_ref} after ${attempts} attempts" >&2
exit 1
