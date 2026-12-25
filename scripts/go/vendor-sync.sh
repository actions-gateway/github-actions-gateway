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
# shellcheck source=scripts/lib/common.sh
source "$repo_root/scripts/lib/common.sh"

# Every module file's path and content hash.
module_files_state() {
	local files
	files="$(git_candidates go.work go.work.sum '*go.mod' '*go.sum' \
		':(exclude,glob)**/vendor/**' | select_present_files)"
	printf '%s\n' "$files"
	git hash-object --stdin-paths <<<"$files"
}

# `go work sync` can raise a requirement in an already-tidied module and leave
# its go.sum short of the /go.mod hash, which only another tidy adds. So repeat
# the pair until a sync changes nothing that the tidy before it wrote.
max_passes=5
for ((pass = 1; ; pass++)); do
	echo "tidying workspace modules (scripts/go/go-work-tidy.sh)..."
	scripts/go/go-work-tidy.sh
	tidied="$(module_files_state)"
	echo "syncing workspace build list (go work sync)..."
	go work sync
	synced="$(module_files_state)"
	[[ "$synced" != "$tidied" ]] || break
	if ((pass == max_passes)); then
		echo "ERROR: 'go work sync' still changes module files after $max_passes tidy-and-sync passes." >&2
		echo "Read 'git diff' on go.mod and go.sum to see what keeps moving." >&2
		exit 1
	fi
done
echo "re-vendoring workspace (go work vendor)..."
go work vendor
echo "re-vendoring tools module (cd tools && go mod vendor)..."
(cd tools && GOWORK=off go mod vendor)
echo "re-vendoring devtools module (cd devtools && go mod vendor)..."
(cd devtools && GOWORK=off go mod vendor)
echo "regenerating THIRD-PARTY-NOTICES (scripts/release/gen-third-party-notices.sh)..."
scripts/release/gen-third-party-notices.sh
echo "vendor sync complete — review 'git status' for any updated files."
