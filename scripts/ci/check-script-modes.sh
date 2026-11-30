#!/usr/bin/env bash
#
# check-script-modes.sh — fail when a script under scripts/ carries the wrong
# executable bit for how it is used. The rule is positional:
#
#   scripts/**/*-test.sh  a suite `make scripts-test` runs by path — executable,
#                         even under a lib/ directory: the suffix is read first
#   scripts/**/lib/*.sh   sourced by a caller, never run — must NOT be executable
#   every other .sh       run as a command — must be executable
#
# Both directions are checked, with no allowlist: a library at 755 would read
# as an entry point. Mode is read from the index for a tracked file, because
# that is what a clone gets, and from the filesystem for an
# untracked-and-not-gitignored one, so a new script is checked by its own first
# `make check`. Why the rule exists: docs/development/bash-style.md § "Shared
# helpers and Makefile wiring".
#
# Usage:
#   check-script-modes.sh [script.sh ...]
#
# With no scripts named, every present scripts/**/*.sh is checked. Exits 1 on
# any finding, and 2 when the selection returned nothing at all, which would
# otherwise let the gate pass by checking nothing.
set -euo pipefail
shopt -s inherit_errexit

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=scripts/lib/common.sh
source "$SCRIPT_DIR/../lib/common.sh"

# git_candidates is cwd-sensitive by contract, and its pathspec is root-relative.
cd "$(git rev-parse --show-toplevel)"

# wants_executable PATH — 0 when PATH should carry the executable bit.
# A `lib/` path component is the source-only marker; anything else is a command.
# A `*-test.sh` is checked first, because `make scripts-test` runs one by path
# wherever it is filed, a library's own suite included.
wants_executable() {
	[[ "$1" == *-test.sh || "$1" != */lib/* ]]
}

# indexed_mode PATH — the file's mode in the git index, empty when untracked.
# `git ls-files -s` prints `<mode> <sha> <stage>\t<path>`, and git records only
# 100644 and 100755 for a regular file.
indexed_mode() {
	git ls-files -s -- "$1" | awk 'NR == 1 { print $1 }'
}

# is_executable PATH — 0 when the file is executable as a clone would get it:
# the index mode when tracked, the filesystem bit when not.
is_executable() {
	local path="$1" mode
	mode="$(indexed_mode "$path")"
	if [[ -n "$mode" ]]; then
		[[ "$mode" == 100755 ]]
	else
		[[ -x "$path" ]]
	fi
}

# select_scripts — every present scripts/**/*.sh, tracked or
# untracked-and-not-gitignored, one per line. Both halves come from common.sh
# rather than a local `git ls-files`: git_candidates sets core.quotePath=false,
# without which a non-ASCII path is C-quoted, matches no file, and still counts
# toward the total; select_present_files drops deleted-but-tracked paths and
# the duplicate stages `--cached` emits for an unmerged path.
select_scripts() {
	git_candidates 'scripts/*.sh' | select_present_files
}

main() {
	local -a scripts=()
	if (($# > 0)); then
		scripts=("$@")
	else
		mapfile -t scripts < <(select_scripts)
	fi

	if ((${#scripts[@]} == 0)); then
		echo "check-script-modes: selected no scripts — the gate would pass by checking nothing" >&2
		exit 2
	fi

	local path findings=0
	for path in "${scripts[@]}"; do
		if wants_executable "$path"; then
			if ! is_executable "$path"; then
				echo "check-script-modes: $path is run as a command but is not executable" >&2
				echo "  fix: git update-index --chmod=+x $path" >&2
				findings=$((findings + 1))
			fi
		else
			if is_executable "$path"; then
				echo "check-script-modes: $path is sourced, not run, but is executable" >&2
				echo "  fix: git update-index --chmod=-x $path" >&2
				findings=$((findings + 1))
			fi
		fi
	done

	if ((findings > 0)); then
		echo "check-script-modes: FAILED — ${findings} script(s) with the wrong mode" >&2
		exit 1
	fi
	echo "check-script-modes: ok (${#scripts[@]} scripts)"
}

[[ -n "${CHECK_SCRIPT_MODES_LIB_ONLY:-}" ]] || main "$@"
