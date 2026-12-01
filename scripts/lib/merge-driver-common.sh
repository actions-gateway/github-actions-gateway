#!/usr/bin/env bash
#
# merge-driver-common.sh — the shell every merge driver in this repo shares.
# Sourced, never executed: merge_driver_exec handles --help and --install, then
# builds and execs devtools/git/mergedriver, which is where the merge happens.
# The entry point is shell, and --install sits ahead of the build, because git
# runs the configured driver path directly, in a clone where nothing is built.
#
# Callers set, before merge_driver_exec:
#   DRIVER_SUBCOMMAND  the mergedriver subcommand
#   DRIVER_NAME        the `merge.<name>` git config key
#   DRIVER_LOG         the prefix on this driver's stderr lines
#   DRIVER_PATH        the driver's repo-relative path, written into that config
#   DRIVER_DESC        the config's human-readable `.name`
#   DRIVER_SELF        ${BASH_SOURCE[0]} of the caller, for --help
set -euo pipefail
shopt -s inherit_errexit

# merge_driver_note MSG — one line of driver commentary on stderr, so a
# resolution (or a refusal) is never silent.
merge_driver_note() {
	printf '%s: %s\n' "$DRIVER_LOG" "$1" >&2
}

# _merge_driver_build BIN ERRFILE — build the driver binary to a sibling of BIN
# and rename it in, keeping the build's output in ERRFILE so a failure names a
# cause. BIN is shared by concurrent invocations, and go's cross-filesystem
# placement would let one exec an incomplete file; the rename is atomic
# whichever route go took, and every build emits the same bytes so the winner
# does not matter (docs/development/testing.md § The fast gates fan out past the
# heavy-build semaphore).
#
# devtools/ is outside the Go workspace, hence GOWORK=off; see
# docs/development/go-workspaces.md.
_merge_driver_build() {
	local bin="$1" errfile="$2" root tmp
	root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
	mkdir -p "$(dirname "$bin")"
	tmp="$bin.build.$$"
	if ! (cd "$root/devtools" && GOWORK=off go build -o "$tmp" ./git/mergedriver) >"$errfile" 2>&1; then
		rm -f "$tmp"
		return 1
	fi
	if ! mv -f "$tmp" "$bin" >>"$errfile" 2>&1; then
		rm -f "$tmp"
		return 1
	fi
}

# _merge_driver_source_key ROOT — a hash of every file the driver build reads,
# by path and content. The driver imports only the standard library and
# devtools/git/, which merge-driver-common-test.sh asserts.
_merge_driver_source_key() {
	local dir="$1/devtools" files hashes
	mapfile -t files < <(find "$dir/git" "$dir/go.mod" "$dir/go.sum" -name '*.go' -o -name 'go.mod' -o -name 'go.sum' 2>/dev/null | LC_ALL=C sort)
	(( ${#files[@]} > 0 )) || return 1
	hashes="$(printf '%s\n' "${files[@]}" | git hash-object --stdin-paths)"
	paste -d ' ' <(printf '%s\n' "$hashes") <(printf '%s\n' "${files[@]#"$dir/"}") \
		| git hash-object --stdin | cut -c1-16
}

# _merge_driver_unbuilt_fallback BASE OURS THEIRS MARKER PATH ERRFILE — the one
# path that cannot go through the Go driver, because the Go driver is what
# failed to build. Redo the merge the way git would have and keep whatever it
# produces, exactly as an uncertain merge does. Exit status stays under 128 so
# git records a conflict rather than reading the driver as crashed.
#
# ERRFILE is the build's own output, relayed line by line under this driver's
# prefix, so a failed build names its cause.
_merge_driver_unbuilt_fallback() {
	local base="$1" ours="$2" theirs="$3" marker="$4" path="$5" errfile="$6" rc=0 line
	if [[ -s "$errfile" ]]; then
		merge_driver_note 'the build failed with:'
		while IFS= read -r line; do
			merge_driver_note "  $line"
		done <"$errfile"
	fi
	git merge-file --marker-size="$marker" "$ours" "$base" "$theirs" >/dev/null 2>&1 || rc=$?
	if (( rc == 0 )); then
		merge_driver_note "the driver could not be built; the plain three-way merge resolved it cleanly"
		exit 0
	fi
	merge_driver_note "the driver could not be built; left ordinary conflict markers in $path"
	exit 1
}

# merge_driver_install — point this clone's git config at the driver. Repo-local
# by construction (never --global), and the script path stays relative so it
# resolves in the main checkout and in every linked worktree, which share one
# config file. The same reason core.hooksPath is relative in `make hooks`.
#
# Deliberately ahead of the build: installing is metadata, so it must work in a
# clone with no Go toolchain and before anything has been compiled.
merge_driver_install() {
	git config "merge.$DRIVER_NAME.name" "$DRIVER_DESC"
	git config "merge.$DRIVER_NAME.driver" "$DRIVER_PATH %O %A %B %L %P %S %X %Y"
	printf 'merge driver installed: merge.%s -> %s\n' "$DRIVER_NAME" "$DRIVER_PATH"
	[[ -n "${DRIVER_INSTALL_NOTE:-}" ]] && printf '%s\n' "$DRIVER_INSTALL_NOTE"
	return 0
}

# merge_driver_exec "$@" — handle --help/--install, then hand the merge to the
# binary.
merge_driver_exec() {
	if [[ "${1:-}" == "--help" || "${1:-}" == "-h" ]]; then
		# The caller's header comment block is the documentation; print it
		# without the `#`.
		awk 'NR == 1 { next } /^#/ { sub(/^#[ ]?/, ""); print; next } { exit }' "$DRIVER_SELF"
		exit 0
	fi

	if [[ "${1:-}" == "--install" ]]; then
		merge_driver_install
		exit 0
	fi

	local root bin builderr key
	root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
	key="$(_merge_driver_source_key "$root")" || key=''

	# A binary named for its sources is current by construction, so a merge
	# skips the build, which costs a go invocation even when go's cache has it.
	if [[ -n "$key" ]]; then
		bin="$root/.build/mergedriver-$key"
		[[ -x "$bin" ]] && exec "$bin" "$DRIVER_SUBCOMMAND" "$@"
	else
		bin="$root/.build/mergedriver"
	fi

	builderr="$(mktemp "${TMPDIR:-/tmp}/${DRIVER_NAME}-build.XXXXXX")"
	trap 'rm -f "$builderr"' EXIT

	if ! _merge_driver_build "$bin" "$builderr"; then
		local marker="${4:-7}"
		[[ "$marker" =~ ^[0-9]+$ ]] && (( marker >= 7 )) || marker=7
		_merge_driver_unbuilt_fallback "${1:-}" "${2:-}" "${3:-}" "$marker" "${5:-the merged file}" "$builderr"
	fi

	# A source edited mid-build would leave the key naming the wrong binary, so
	# move it off the keyed path and use it this once.
	if [[ -n "$key" && "$(_merge_driver_source_key "$root" || true)" != "$key" ]]; then
		mv -f "$bin" "$root/.build/mergedriver"
		bin="$root/.build/mergedriver"
	fi
	find "$root/.build" -maxdepth 1 -name 'mergedriver-*' ! -name "${bin##*/}" ! -name '*.build.*' -mmin +60 -delete 2>/dev/null || true

	# exec replaces this process, so the EXIT trap never runs past here.
	rm -f "$builderr"
	exec "$bin" "$DRIVER_SUBCOMMAND" "$@"
}
