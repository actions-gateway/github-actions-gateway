#!/usr/bin/env bash
#
# check-comment-body.sh — entry point for check-comment-body.py, which fails a
# change that adds a line to a Go in-body comment block over three lines.
#
# Usage: check-comment-body.sh [--base REV] [--all]
set -euo pipefail
shopt -s inherit_errexit

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=scripts/lib/common.sh
source "$SCRIPT_DIR/../lib/common.sh"

bin="$(devtool_bin "$SCRIPT_DIR/../../devtools" ci/commentcap)"
exec python3 "$SCRIPT_DIR/check-comment-body.py" --bin "$bin" "$@"
