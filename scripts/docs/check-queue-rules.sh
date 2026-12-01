#!/usr/bin/env bash
#
# check-queue-rules.sh — entry point for the backlog store rules, which are
# check-queue-rules.py. A gate is a scripts/ shell file because the Makefile
# recipe, the workflow step and gate-list.sh's derivation all key on one, and a
# recipe reading `python3 <file>` satisfies none of them.
#
# Usage: check-queue-rules.sh
set -euo pipefail
shopt -s inherit_errexit

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

exec python3 "$SCRIPT_DIR/check-queue-rules.py" "$@"
