#!/usr/bin/env bash
#
# vendor-sync.sh - Re-sync the workspace module files, vendor trees, and
# notices: tidy every module, `go work sync`, `go work vendor`, `go mod vendor`
# in tools/ and devtools/ (GOWORK=off), then regenerate THIRD-PARTY-NOTICES. The
# one command that clears tidy-check, vendor-check and license-notices, run by
# hand after a dependency change and by the dependabot-go-sync workflow:
# docs/development/go-workspaces.md § Changing dependencies.
# It mutates the working tree; it no-ops when the committed tree is in sync.
# Usage: scripts/go/vendor-sync.sh
set -euo pipefail
shopt -s inherit_errexit

repo_root="$(git rev-parse --show-toplevel)"
cd "$repo_root"

echo "tidying workspace modules (scripts/go/go-work-tidy.sh)..."
scripts/go/go-work-tidy.sh
echo "syncing workspace build list (go work sync)..."
go work sync
echo "re-vendoring workspace (go work vendor)..."
go work vendor
echo "re-vendoring tools module (cd tools && go mod vendor)..."
(cd tools && GOWORK=off go mod vendor)
echo "re-vendoring devtools module (cd devtools && go mod vendor)..."
(cd devtools && GOWORK=off go mod vendor)
echo "regenerating THIRD-PARTY-NOTICES (scripts/release/gen-third-party-notices.sh)..."
scripts/release/gen-third-party-notices.sh
echo "vendor sync complete — review 'git status' for any updated files."
