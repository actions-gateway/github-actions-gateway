#!/usr/bin/env bash
#
# pr-requeue-eligible.sh — this repo's entry point for the re-enqueue gate.
#
# The logic is pr-requeue-eligible.py, vendored unmodified
# (docs/development/skills.md § Vendored from the skills repo). The wrapper adds
# nothing today; it is where a repo-specific default would go, and the path
# call sites and docs name. What the gate decides:
# docs/development/parallel-dispatch.md § The merge model.
#
# Usage:
#   pr-requeue-eligible.sh --assess  <pr>   # before rebasing; records a verdict
#   pr-requeue-eligible.sh --rebased <pr>   # after the rebase is pushed; re-binds
#                                           # the record to the new head
#   pr-requeue-eligible.sh --confirm <pr>   # after CI is green; gates the enqueue
#
# Exit: 0 eligible, 1 not eligible (reason on stdout), 2 usage error or a probe
#       that could not run (reason on stderr).
set -euo pipefail
shopt -s inherit_errexit

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

exec python3 "$SCRIPT_DIR/pr-requeue-eligible.py" "$@"
