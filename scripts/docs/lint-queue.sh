#!/usr/bin/env bash
#
# lint-queue.sh — entry point for the backlog store's own format lint: the
# vendored queue.py's `lint`, a pure function of the store directory.
# check-queue-rules.sh carries the rules that depend on what the branch changed.
#
# Read the count, not just the exit code: `lint` reports `0 item(s) OK` at exit
# 0 for a directory holding no items. The explicit --store below is what keeps
# a wrong store from being silent here.
# Usage: lint-queue.sh
set -euo pipefail
shopt -s inherit_errexit

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(git rev-parse --show-toplevel)"

exec python3 "$SCRIPT_DIR/queue.py" --store "$REPO_ROOT/docs/queue" lint "$@"
