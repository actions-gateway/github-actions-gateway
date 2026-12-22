#!/usr/bin/env bash
#
# dependabot-deps-sync.sh - Sync a Dependabot Go bump from a job that holds a
# write token. Runs `make deps-sync`, or only `make vendor-sync` when the tree
# changes tools/: deps-sync builds and runs controller-gen and crd-ref-docs from
# tools/vendor, and vendor-sync runs no dependency code.
# docs/design/05-security.md
# Usage: scripts/ci/dependabot-deps-sync.sh BASE_REF
set -euo pipefail
shopt -s inherit_errexit

(($# == 1)) || {
	echo "usage: scripts/ci/dependabot-deps-sync.sh BASE_REF" >&2
	exit 2
}

cd "$(git rev-parse --show-toplevel)"
merge_base="$(git merge-base "$1" HEAD)"

# Against the working tree, since the stale-PR replay syncs before it commits.
# A diff that errors reads as changed, which is the safe side.
if git diff --quiet "$merge_base" -- tools; then
	make deps-sync
else
	echo "tools/ changed since $merge_base: re-vendoring only, generated output is left to a maintainer."
	make vendor-sync
fi
