#!/usr/bin/env bash
#
# git-merge-script-index.sh — a git merge driver for scripts/README.md, the
# registry every new gated script must add a row to. It merges each per-group
# table's rows as a set keyed on the link in column 1, the cell
# check-script-docs.sh reads, and leaves git's ordinary conflict markers, with a
# one-line reason on stderr, for anything it is not certain about, including a
# merged result listing one script twice. The merge is Go, in
# devtools/git/mergedriver; this script is the entry point git config names.
# What a driver refuses and where it does not run:
# docs/development/maintaining-backlog.md § "The merge drivers: resolve registry rows by key, not by line position".
#
# One-time setup, per clone:   make merge-driver
#
# Usage (as configured by --install; git substitutes the placeholders):
#   git-merge-script-index.sh %O %A %B %L %P %S %X %Y
#     %O base   %A ours (the result is written here)   %B theirs
#     %L conflict-marker size   %P the real pathname
#     %S %X %Y conflict labels (git >= 2.44; older git is handled)
set -euo pipefail
shopt -s inherit_errexit

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

DRIVER_SUBCOMMAND='scriptindex'
DRIVER_NAME='scriptindex'
DRIVER_PATH='scripts/docs/git-merge-script-index.sh'
DRIVER_DESC='scripts/README.md: merge registry rows by script path, else conflict markers'
DRIVER_INSTALL_NOTE='  scripts/README.md conflicts now resolve by script path during merge/rebase;
  anything ambiguous still gets ordinary conflict markers.'
DRIVER_LOG='merge-script-index'
DRIVER_SELF="${BASH_SOURCE[0]}"

# shellcheck source=scripts/lib/merge-driver-common.sh
. "$SCRIPT_DIR/../lib/merge-driver-common.sh"

merge_driver_exec "$@"
