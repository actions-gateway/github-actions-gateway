#!/usr/bin/env bash
#
# Fail when any present file contains a leftover merge-conflict marker line
# (the seven-char <<<<<<< / ======= / >>>>>>> forms, or diff3's |||||||).
# Backs `make conflict-markers-check` and the `conflict-markers` CI workflow;
# why: docs/development/testing.md § "The conflict-marker gate".
# Usage: check-conflict-markers.sh [file...]
#   With no args, scans every present file (tracked, or untracked and not
#   gitignored) except the vendored trees, whose third-party files may hold
#   marker-shaped fixture lines. Explicit file args override the file set.
# Exits 1 on a marker, 2 when the file list or a file in it could not be read.
set -euo pipefail
shopt -s inherit_errexit

# The library is resolved from this script's own location, not from the git root
# below: the root is whatever tree the gate is pointed at, which the test suite
# scopes to a throwaway repo that has no scripts/lib/.
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=scripts/lib/common.sh
source "$SCRIPT_DIR/../lib/common.sh"

REPO_ROOT="$(git rev-parse --show-toplevel)"
cd "$REPO_ROOT"

# Assembled from character classes so this script's own source never trips the
# scan. A marker is exactly seven repeated chars at line start: <<<<<<< and
# >>>>>>> carry a " label" (or end the line), ======= stands alone — an eighth
# "=" is a Markdown setext underline and stays legal — and ||||||| is diff3's
# common-ancestor divider.
readonly MARKER_RE='^([<]{7}|[>]{7}|[|]{7})( |$)|^[=]{7}$'

unread() {
	echo "conflict-markers: could not read $1, so the scan is incomplete" >&2
	exit 2
}

# scan_files — print the marker lines in the NUL-delimited files on stdin. grep exits
# 1 for no match and above 1 for a file it could not open; only the second fails.
scan_files() {
	# shellcheck disable=SC2016  # expanded by the inner bash, once per xargs batch
	xargs -0 bash -c 'grep -HInE "$0" -- "$@" || (($? == 1))' "$MARKER_RE"
}

if (( $# > 0 )); then
	matches="$(printf '%s\0' "$@" | scan_files)" || unread "every named file"
else
	# Selection drops a deleted-but-tracked path, which `--cached` still lists and
	# grep could not open. NUL-delimited into xargs, since the tracked tree is far
	# past ARG_MAX.
	files="$(git_candidates . ':(exclude)vendor' ':(exclude)tools/vendor' |
		select_present_files)" || unread "the file list"
	matches="$(tr '\n' '\0' <<<"$files" | scan_files)" || unread "every listed file"
fi

if [[ -n "$matches" ]]; then
	echo "conflict-markers: leftover merge-conflict marker(s) found:"
	echo "$matches"
	echo "resolve the conflict fully (git diff --check flags these per-file), then retry"
	exit 1
fi
echo "conflict-markers: ok (no leftover merge markers in the scanned files)"
