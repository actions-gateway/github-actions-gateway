#!/usr/bin/env bash
#
# pr-mergeability-watch.sh — this repo's entry point for the mergeability watch.
# The logic is pr-mergeability-watch.py, vendored unmodified
# (docs/development/skills.md § Vendored from the skills repo), so this wrapper
# is the one place a repo specific lives: the `--gate` default below. Every
# argument is forwarded, so `--interval`, `--timeout`, `--trunk` and a `--gate`
# override all reach the Python.
#
# Usage: pr-mergeability-watch.sh <pr> [args...]
set -euo pipefail
shopt -s inherit_errexit

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

exec python3 "$SCRIPT_DIR/pr-mergeability-watch.py" --gate 'make check' "$@"
