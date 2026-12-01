#!/usr/bin/env bash
#
# check-test-cache-inputs.sh — entry point for the out-of-module test read gate,
# whose logic is check-test-cache-inputs.py. The wrapper exists because the
# Makefile recipe, the workflow step and gate-lists.mk's derivation all key on a
# gate being a scripts/ shell file, and it brings the gate under the shell
# linter and the errexit prologue check.
#
# Usage: check-test-cache-inputs.sh [--list]
set -euo pipefail
shopt -s inherit_errexit

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

exec python3 "$SCRIPT_DIR/check-test-cache-inputs.py" "$@"
