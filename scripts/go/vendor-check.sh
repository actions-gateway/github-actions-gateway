#!/usr/bin/env bash
#
# vendor-check.sh - Fail if the committed vendor trees (vendor/, tools/vendor/,
# devtools/vendor/) drift from go.sum: it re-runs the workspace-vendor flow,
# which re-fetches every module verified against go.sum, and fails on any diff.
# Why, and the remedy when a Dependabot bump fails here:
# docs/operations/release.md § Build inputs and the signer binary are
# integrity-checked; docs/development/go-workspaces.md § Changing dependencies.
# Single source of truth for `make vendor-check` and the CI vendor-check job.
# Usage: scripts/go/vendor-check.sh
set -euo pipefail
shopt -s inherit_errexit

repo_root="$(git rev-parse --show-toplevel)"
cd "$repo_root"
# shellcheck source=scripts/lib/common.sh
source "$repo_root/scripts/lib/common.sh"

# Regenerate both vendor trees from go.mod/go.sum. `go work vendor` re-fetches
# every workspace module (hash-verified against each module's go.sum) into the
# shared vendor/. The tools module has its own vendor/ outside the workspace,
# regenerated the same way the build consumes it (GOWORK=off).
echo "re-vendoring workspace (go work vendor)..."
go_retry_transient go work vendor
echo "re-vendoring tools module (cd tools && go mod vendor)..."
(cd tools && GOWORK=off go_retry_transient go mod vendor)
echo "re-vendoring devtools module (cd devtools && go mod vendor)..."
(cd devtools && GOWORK=off go_retry_transient go mod vendor)

# Any drift means the committed tree does not match what go.mod+go.sum produce.
drift=0
git diff --exit-code -- vendor/ tools/vendor/ devtools/vendor/ || drift=1
# `git diff` does not see a file the flow created and nobody has added.
untracked="$(git ls-files --others --exclude-standard -- vendor/ tools/vendor/ devtools/vendor/)"
if [[ -n "$untracked" ]]; then
	printf 'untracked: %s\n' "$untracked"
	drift=1
fi
if ((drift)); then
	echo "" >&2
	echo "ERROR: vendor/, tools/vendor/ or devtools/vendor/ is out of sync with go.sum (drift shown above)." >&2
	echo "A committed vendor tree that doesn't match its go.sum hashes is a supply-chain risk." >&2
	echo "Re-sync and commit: 'make vendor-sync'" >&2
	echo "(see docs/development/go-workspaces.md § Changing dependencies)." >&2
	exit 1
fi

echo "vendor/, tools/vendor/ and devtools/vendor/ are consistent with go.sum."
