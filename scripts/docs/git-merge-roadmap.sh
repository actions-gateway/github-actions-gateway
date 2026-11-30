#!/usr/bin/env bash
#
# git-merge-roadmap.sh — a git merge driver for docs/roadmap.md. It merges the
# page's annotated bullets by the backlog IDs in their `<!-- q:QN -->`
# annotation, and leaves git's ordinary conflict markers, with a one-line reason
# on stderr, for anything it is not certain about. The merge is Go, in
# devtools/git/mergedriver; this script is the entry point git config names.
# Why, what it refuses, and where it does not run:
# docs/development/maintaining-backlog.md § "And for `docs/roadmap.md`".
#
# One-time setup, per clone:   make merge-driver
#
# Usage (as configured by --install; git substitutes the placeholders):
#   git-merge-roadmap.sh %O %A %B %L %P %S %X %Y
#     %O base   %A ours (the result is written here)   %B theirs
#     %L conflict-marker size   %P the real pathname
#     %S %X %Y conflict labels (git >= 2.44; older git is handled)
set -euo pipefail
shopt -s inherit_errexit

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

DRIVER_SUBCOMMAND='roadmap'
DRIVER_NAME='roadmap'
DRIVER_PATH='scripts/docs/git-merge-roadmap.sh'
DRIVER_DESC='docs/roadmap.md: merge annotated bullets by backlog ID, else conflict markers'
DRIVER_INSTALL_NOTE='  docs/roadmap.md conflicts now resolve by <!-- q:QN --> binding during merge/rebase;
  anything ambiguous still gets ordinary conflict markers.'
DRIVER_LOG='merge-roadmap'
DRIVER_SELF="${BASH_SOURCE[0]}"

# shellcheck source=scripts/lib/merge-driver-common.sh
. "$SCRIPT_DIR/../lib/merge-driver-common.sh"

merge_driver_exec "$@"
