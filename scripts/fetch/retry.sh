#!/usr/bin/env bash
# retry.sh — run an arbitrary command with bounded retries and linear backoff,
# for idempotent release steps that push to GHCR (cosign sign/attest, helm push)
# and can hit a transient registry error. Sibling of pull-image-with-retry.sh,
# which is docker-pull-specific.
#
# Usage:
#   scripts/fetch/retry.sh <command> [args...]
#   scripts/fetch/retry.sh cosign sign --yes "$IMAGE"
#
# Environment:
#   RETRY_ATTEMPTS  — max attempts                            (default: 5)
#   RETRY_DELAY     — base seconds, scaled by attempt number  (default: 5)
#   RETRY_ATTEMPT_TIMEOUT — seconds one attempt may take; above any one push,
#                           signature or layer fetch a caller makes (default: 600)

set -euo pipefail
shopt -s inherit_errexit

if [[ $# -eq 0 ]]; then
  echo "usage: $0 <command> [args...]" >&2
  exit 2
fi

attempts="${RETRY_ATTEMPTS:-5}"
delay="${RETRY_DELAY:-5}"
limit="${RETRY_ATTEMPT_TIMEOUT:-600}"
# shellcheck source=scripts/lib/bounded.sh
source "$(dirname "${BASH_SOURCE[0]}")/../lib/bounded.sh"

for (( attempt = 1; attempt <= attempts; attempt++ )); do
  if run_bounded "$limit" "$@"; then
    exit 0
  fi
  if (( attempt < attempts )); then
    echo "command failed (attempt ${attempt}/${attempts}); retrying in $(( delay * attempt ))s: $*" >&2
    sleep "$(( delay * attempt ))"
  fi
done

echo "command failed after ${attempts} attempts: $*" >&2
exit 1
