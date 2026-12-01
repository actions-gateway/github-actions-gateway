#!/usr/bin/env bash
#
# check-comment-header.sh — entry point for check-comment-header.py, which fails
# a change that adds a shell or Python script whose header runs over 30 lines.
#
# Usage: check-comment-header.sh [--base REV] [--all]
set -euo pipefail
shopt -s inherit_errexit

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

exec python3 "$SCRIPT_DIR/check-comment-header.py" "$@"
