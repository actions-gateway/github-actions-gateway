#!/usr/bin/env bash
#
# check-make-targets.sh — entry point for the named-but-absent make target gate,
# which is check-make-targets.py. A gate is a scripts/ shell file because the
# Makefile recipe, the workflow step and gate-list.sh's derivation all key on
# one, and a recipe reading `python3 <file>` satisfies none of them.
#
# Usage: check-make-targets.sh [--root DIR] [file.md ...]
set -euo pipefail
shopt -s inherit_errexit

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

exec python3 "$SCRIPT_DIR/check-make-targets.py" "$@"
