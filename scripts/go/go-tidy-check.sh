#!/usr/bin/env bash
#
# go-tidy-check.sh - Fail if any module's go.mod/go.sum drifts from the tidy
# flow: it re-runs scripts/go/go-work-tidy.sh + `go work sync` and fails on any
# diff in go.mod / go.sum / go.work / go.work.sum. vendor/ is the sibling
# vendor-check gate's. Single source of truth for `make tidy-check` and the CI
# tidy-check job. Why: docs/development/go-workspaces.md § Module-file tidiness
# is gated in CI; the remedy when a bump fails here: § Changing dependencies.
#
# Usage: scripts/go/go-tidy-check.sh
#   GO_FETCH_ATTEMPTS and GO_FETCH_RETRY_DELAY bound the retry on a
#   module-proxy transport error (see go_retry_transient in scripts/lib/common.sh).
set -euo pipefail
shopt -s inherit_errexit

repo_root="$(git rev-parse --show-toplevel)"
cd "$repo_root"

# shellcheck source=scripts/lib/common.sh
source "$repo_root/scripts/lib/common.sh"

# Re-run the documented tidy flow (go-work-tidy.sh tidies every module, the
# workspace members in go.work order; `go work sync` pushes the resolved build
# list back into each module).
# Both touch only go.mod/go.sum/go.work.sum — never the vendored source.
echo "tidying workspace modules (scripts/go/go-work-tidy.sh)..."
go_retry_transient scripts/go/go-work-tidy.sh
echo "syncing workspace build list (go work sync)..."
go_retry_transient go work sync

# Any drift means the committed module files are not in tidy-canonical form.
drift=0
git diff --exit-code -- '**/go.mod' '**/go.sum' go.work go.work.sum || drift=1
# `git diff` does not see a file the flow created and nobody has added.
untracked="$(git ls-files --others --exclude-standard -- '**/go.mod' '**/go.sum' go.work go.work.sum)"
if [[ -n "$untracked" ]]; then
	printf 'untracked: %s\n' "$untracked"
	drift=1
fi
if ((drift)); then
	echo "" >&2
	echo "ERROR: a go.mod/go.sum/go.work.sum is not tidy (drift shown above)." >&2
	echo "The committed module files differ from what the tidy flow produces." >&2
	echo "Re-sync and commit: 'make vendor-sync'" >&2
	echo "(see docs/development/go-workspaces.md § Changing dependencies)." >&2
	exit 1
fi

echo "all go.mod/go.sum/go.work.sum files are tidy."
