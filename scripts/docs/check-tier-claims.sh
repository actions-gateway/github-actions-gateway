#!/usr/bin/env bash
#
# check-tier-claims.sh — entry point for the prose tier-claim stamps, which are
# check-tier-claims.py. A gate is a scripts/ shell file because the Makefile
# recipe, the workflow step and gate-list.sh's derivation all key on one.
#
# Usage: check-tier-claims.sh [--write] [page.md...]
set -euo pipefail
shopt -s inherit_errexit

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

exec python3 "$SCRIPT_DIR/check-tier-claims.py" "$@"
