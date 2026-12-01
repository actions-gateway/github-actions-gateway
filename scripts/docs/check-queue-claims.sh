#!/usr/bin/env bash
#
# check-queue-claims.sh — entry point for backlog rule 12: the vendored
# queue.py's `claims`, which asserts that every id this branch adds to the store
# holds a `refs/queue-ids/QN` on the remote and is not one this repository has
# already completed (docs/development/queue-id-allocation.md § "Reserving, not
# reporting"). `claims` skips when the remote cannot be read; `--strict` makes
# that a failure and is CI's to pass, since this is also the local gate.
# It is a scripts/ shell file because the Makefile recipe, the workflow step and
# gate-list.sh's derivation all key on one.
#
# Usage: check-queue-claims.sh [--strict] [--allow QNNN] [--allow-shipped QNNN]
set -euo pipefail
shopt -s inherit_errexit

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(git rev-parse --show-toplevel)"

exec python3 "$SCRIPT_DIR/queue.py" --store "$REPO_ROOT/docs/queue" claims "$@"
