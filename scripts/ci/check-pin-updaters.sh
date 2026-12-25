#!/usr/bin/env bash
#
# check-pin-updaters.sh — fail when a pinned version has no updatecli target, no
# Dependabot entry, and no reason in the "Deliberately manual pins" section of
# docs/development/dependency-updates.md. Also fails when an updatecli
# matchpattern stops matching its file.
#
# The rules live in devtools/ci/pincover; this lists the files it reads.
#
# Backs `make pin-updaters-check` (part of `make check`) and the `pin-updaters`
# job in .github/workflows/unit-test.yml. Tests: check-pin-updaters-test.sh.
set -euo pipefail
shopt -s inherit_errexit

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=scripts/lib/common.sh
source "$SCRIPT_DIR/../lib/common.sh"

cd "$(git rev-parse --show-toplevel)"

bin="$(devtool_bin "$SCRIPT_DIR/../../devtools" ci/pincover)"

step "checking that every pinned version has an updater or a documented reason"
git_candidates | select_present_files | "$bin"
