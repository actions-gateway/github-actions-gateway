#!/usr/bin/env bash
#
# check-card-bullets.sh — hold every bullet inside a `.gag-pillars` card to the
# width of the column it renders in (docs/development/website.md § "Card bullets
# fit on one line"). The checking is devtools/docs/cardbullets, whose package
# comment documents the budgets and what a character proxy cannot catch.
#
# Usage: check-card-bullets.sh [page.md...]
# Exits 1 on any finding, and 2 when no card bullet was found at all, since the
# gate would otherwise pass by checking nothing.

set -euo pipefail
shopt -s inherit_errexit

# The library is resolved from this script's own location, not from the git root
# below: the root is whatever tree the gate is pointed at, which a test suite
# scopes to a throwaway repo that has no scripts/lib/.
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=scripts/lib/common.sh
source "$SCRIPT_DIR/../lib/common.sh"
DEVTOOLS_DIR="$SCRIPT_DIR/../../devtools"

# Run from the root so every finding reads as the repo-relative path the reader
# opens.
repo_root="$(git rev-parse --show-toplevel 2>/dev/null || pwd)"
cd "$repo_root"

# Only these two pages carry the grid, per website.md. Naming them rather than
# scanning the tree keeps the gate's subject explicit: a third page adopting the
# cards is a deliberate edit here, not a silent enrolment.
if (($# > 0)); then
    pages=("$@")
else
    pages=(docs/index.md docs/why-gag.md)
fi

# A page that is not there is a refusal, not a pass: the gate's subject would
# otherwise vanish with a rename and take the verdict green with it.
for page in "${pages[@]}"; do
    if [[ ! -f "$page" ]]; then
        printf 'check-card-bullets: %s does not exist, so this gate would check nothing\n' "$page" >&2
        exit 2
    fi
done

# Built and exec'd rather than `go run`: the checker's exit status IS the gate's
# verdict, and `go run` prints its own "exit status 1" line on top of the
# findings. devtools/ is outside the Go workspace, hence GOWORK=off — see
# docs/development/go-workspaces.md.
bin="$(devtool_bin "$DEVTOOLS_DIR" docs/cardbullets)"

"$bin" "${pages[@]}"
