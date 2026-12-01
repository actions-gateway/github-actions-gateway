#!/usr/bin/env bash
#
# git-merge-plan-index.sh — a git merge driver for docs/plan/README.md. It
# merges every table's rows as a set keyed on the plan path in column 1, the
# cell scripts/docs/check-plan-index.sh reads, and leaves git's ordinary
# conflict markers, with a one-line reason on stderr, for anything it is not
# certain about, including a merged result listing one plan in two tables. The
# merge is Go, in devtools/git/mergedriver; this script is the entry point git
# config names. Why and what it refuses:
# docs/development/maintaining-backlog.md § "The same treatment for `docs/plan/README.md`".
# Where it does not run: § "The merge drivers: resolve registry rows by key, not by line position".
#
# One-time setup, per clone:   make merge-driver
#
# Usage (as configured by --install; git substitutes the placeholders):
#   git-merge-plan-index.sh %O %A %B %L %P %S %X %Y
#     %O base   %A ours (the result is written here)   %B theirs
#     %L conflict-marker size   %P the real pathname
#     %S %X %Y conflict labels (git >= 2.44; older git is handled)
set -euo pipefail
shopt -s inherit_errexit

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

DRIVER_SUBCOMMAND='planindex'
DRIVER_NAME='planindex'
DRIVER_PATH='scripts/docs/git-merge-plan-index.sh'
DRIVER_DESC='docs/plan/README.md: merge index rows by plan path, else conflict markers'
DRIVER_INSTALL_NOTE='  docs/plan/README.md conflicts now resolve by plan path during merge/rebase;
  anything ambiguous still gets ordinary conflict markers.'
DRIVER_LOG='merge-plan-index'
DRIVER_SELF="${BASH_SOURCE[0]}"

# shellcheck source=scripts/lib/merge-driver-common.sh
. "$SCRIPT_DIR/../lib/merge-driver-common.sh"

merge_driver_exec "$@"
