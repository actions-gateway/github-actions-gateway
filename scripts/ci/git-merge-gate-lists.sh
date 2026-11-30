#!/usr/bin/env bash
#
# git-merge-gate-lists.sh — a git merge driver for mk/gate-lists.mk. It merges
# the list variables it manages entry by entry, and leaves git's ordinary
# conflict markers, with a one-line reason on stderr, for anything it is not
# certain about. The merge is Go, in devtools/git/mergedriver; this script is
# the entry point git config names. Why, what it refuses, and where it does not
# run: docs/development/maintaining-backlog.md § "And for `mk/gate-lists.mk`".
#
# One-time setup, per clone:   make merge-driver
#
# Usage (as configured by --install; git substitutes the placeholders):
#   git-merge-gate-lists.sh %O %A %B %L %P %S %X %Y
#     %O base   %A ours (the result is written here)   %B theirs
#     %L conflict-marker size   %P the real pathname
#     %S %X %Y conflict labels (git >= 2.44; older git is handled)
#
#   git-merge-gate-lists.sh --managed-vars | --ordered-vars
#     the lists this driver owns, or the subset merged in order, one per line
set -euo pipefail
shopt -s inherit_errexit

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

DRIVER_SUBCOMMAND='gatelists'
DRIVER_NAME='gatelists'
DRIVER_PATH='scripts/ci/git-merge-gate-lists.sh'
DRIVER_DESC='mk/gate-lists.mk: merge gate/suite list entries as a set, else conflict markers'
DRIVER_INSTALL_NOTE='  Makefile gate-list conflicts now resolve entry by entry during merge/rebase;
  anything else in the file still gets ordinary conflict markers.'
DRIVER_LOG='merge-gate-lists'
DRIVER_SELF="${BASH_SOURCE[0]}"

# shellcheck source=scripts/lib/merge-driver-common.sh
. "$SCRIPT_DIR/../lib/merge-driver-common.sh"

merge_driver_exec "$@"
