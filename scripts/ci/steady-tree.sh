#!/usr/bin/env bash
# Run a command, then fail if the commit or the files it was judging changed
# while it ran, because its verdict is then for a tree that no longer exists.
#
# Usage: scripts/ci/steady-tree.sh COMMAND [ARG...]
#
# Exits with the command's status when it fails, 1 when it passes but the tree
# changed, and 2 when the tree cannot be read before or after, whatever the
# command returned. Gitignored files do not count.
set -euo pipefail
shopt -s inherit_errexit

(($# > 0)) || {
	echo "usage: steady-tree.sh COMMAND [ARG...]" >&2
	exit 2
}

work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT

# snapshot — the tree object for every file git does not ignore, tracked or not.
# It stages into a copy of the index, so the caller's own index is untouched. The
# copy keeps its mtime, which git compares with a file's to decide whether to
# re-read it. Callers use `||`, which turns errexit off in here.
snapshot() {
	local index
	index="$(git rev-parse --path-format=absolute --git-path index)" || return
	rm -f "${work}/index"
	[[ ! -f "${index}" ]] || cp -p "${index}" "${work}/index" || return
	GIT_INDEX_FILE="${work}/index" git -C "$(git rev-parse --show-toplevel)" add -A >/dev/null || return
	GIT_INDEX_FILE="${work}/index" git write-tree
}

fail_read() {
	echo "steady-tree: could not read the working tree" >&2
	exit 2
}

head_before="$(git rev-parse HEAD)" || fail_read
tree_before="$(snapshot)" || fail_read

rc=0
"$@" || rc=$?

head_after="$(git rev-parse HEAD)" || fail_read
tree_after="$(snapshot)" || fail_read
[[ "${head_before}" != "${head_after}" || "${tree_before}" != "${tree_after}" ]] || exit "${rc}"

{
	echo "steady-tree: the tree changed while this ran, so the result is not for the tree you have now."
	[[ "${head_before}" == "${head_after}" ]] || echo "  HEAD moved: ${head_before:0:12} to ${head_after:0:12}"
	git diff --name-only --no-renames "${tree_before}" "${tree_after}" | sed 's/^/  changed: /'
	if ((rc == 0)); then
		echo "  It passed, but run it again with nothing editing or committing here."
	else
		echo "  It failed (exit ${rc}). Run it again on a still tree before looking for the cause."
	fi
} >&2
((rc == 0)) || exit "${rc}"
exit 1
