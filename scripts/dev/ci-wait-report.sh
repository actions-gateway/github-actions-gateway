#!/usr/bin/env bash
#
# ci-wait-report.sh: entry point for ci-wait-report.py, which reports how long
# CI jobs wait for a hosted runner against how long they run.
#
# Usage: ci-wait-report.sh [--since ISO] [--until ISO] [--out DIR] [--from DIR] [--cap N]
set -euo pipefail
shopt -s inherit_errexit

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

exec python3 "$SCRIPT_DIR/ci-wait-report.py" "$@"
