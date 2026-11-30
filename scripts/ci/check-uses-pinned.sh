#!/usr/bin/env bash
#
# check-uses-pinned.sh — fail when a GitHub Actions `uses:` reference is pinned
# to anything a third party can move. Why actionlint does not close this, and
# why the scope is every workflow and composite action in the tree and not only
# the ones GitHub runs: docs/operations/release.md § "Actions are pinned to
# full commit SHAs".
#
# The rules and the exempt shapes are in the package comment of
# devtools/ci/usespin, which checks over a real YAML parser: `uses:` appears
# inside a comment in unit-test.yml and could appear inside any `run:` block,
# and neither is a mapping key, so a regex cannot do this. The file selection
# below is derived from the tree, and the checker fails when it finds no
# references at all.
#
# Usage:
#   check-uses-pinned.sh [file...]     # defaults to every workflow/action file
#
# Backs `make uses-pinned-check` (part of `make check`) and the `uses-pinned` job
# in .github/workflows/unit-test.yml. Assertions: scripts/ci/check-uses-pinned-test.sh.
set -euo pipefail
shopt -s inherit_errexit

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=scripts/lib/common.sh
source "$SCRIPT_DIR/../lib/common.sh"
DEVTOOLS_DIR="$SCRIPT_DIR/../../devtools"

repo_root="$(git rev-parse --show-toplevel 2>/dev/null || pwd)"
cd "$repo_root"

files=("$@")
if ((${#files[@]} == 0)); then
	# Untracked-but-not-ignored files are included on purpose: a brand-new
	# workflow must be checked by its own first `make check`, not first by the
	# commit that tracks it. Vendored
	# action.yml files belong to third-party modules and are not ours to pin.
	mapfile -t files < <(
		git_candidates \
			':(glob)**/.github/workflows/*.yml' \
			':(glob)**/.github/workflows/*.yaml' \
			':(glob)**/action.yml' \
			':(glob)**/action.yaml' \
			':(exclude)*vendor/*' | select_present_files
	)
fi

if ((${#files[@]} == 0)); then
	die "no workflow or action files found under $repo_root. Either this repo has none,
       or the pathspec above stopped matching — an empty file set would otherwise
       report green having checked nothing."
fi

# Built and exec'd rather than `go run`: the checker's exit status IS the gate's
# verdict, and `go run` prints its own "exit status 1" line on top of the
# findings. devtools/ is outside the Go workspace, hence GOWORK=off — see
# docs/development/go-workspaces.md.
bin="$(devtool_bin "$DEVTOOLS_DIR" ci/usespin)"

step "checking \`uses:\` pins across ${#files[@]} workflow/action file(s)"
"$bin" "${files[@]}"
