#!/usr/bin/env bash
#
# check-row-commits.sh — entry point for the row-deletion commit rule, which is
# check-row-commits.py. A gate is a scripts/ shell file because the Makefile
# recipe, the workflow step and gate-list.sh's derivation all key on one.
#
# Usage: check-row-commits.sh
set -euo pipefail
shopt -s inherit_errexit

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

exec python3 "$SCRIPT_DIR/check-row-commits.py" "$@"
