#!/usr/bin/env bash
#
# check-design-scope.sh — entry point for the design-doc scope rule, which is
# check-design-scope.py. A gate is a scripts/ shell file because the Makefile
# recipe, the workflow step and gate-list.sh's derivation all key on one.
#
# Usage: check-design-scope.sh [--base REV]
set -euo pipefail
shopt -s inherit_errexit

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

exec python3 "$SCRIPT_DIR/check-design-scope.py" "$@"
