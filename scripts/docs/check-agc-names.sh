#!/usr/bin/env bash
#
# check-agc-names.sh — entry point for the AGC Deployment-name rules, which are
# check-agc-names.py. A gate is a scripts/ shell file because the Makefile
# recipe, the workflow step and gate-list.sh's derivation all key on one.
#
# Usage: check-agc-names.sh
set -euo pipefail
shopt -s inherit_errexit

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

exec python3 "$SCRIPT_DIR/check-agc-names.py" "$@"
