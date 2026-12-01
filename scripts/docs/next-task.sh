#!/usr/bin/env bash
#
# next-task.sh — print a kickoff prompt for the top ready item in the backlog.
# The logic is `queue.py next`, which reads docs/queue/, lists open pull
# requests and skips an item one already names; --allow QNNN takes it anyway.
#
# Usage:
#   claude -n "$(scripts/docs/next-task.sh --title)" "$(scripts/docs/next-task.sh)"
#     -> session named "QN: <title>", prompted with the full kickoff; the Q-ID
#        keeps `claude --resume` history and after-the-fact metrics readable
#   scripts/docs/next-task.sh [--title]   # just print

set -euo pipefail
shopt -s inherit_errexit

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

exec python3 "$SCRIPT_DIR/queue.py" next "$@"
