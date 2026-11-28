#!/usr/bin/env bash
#
# Shellcheck every shell script in the tree outside the vendored trees and test
# fixtures — the selection is shell_candidates in scripts/lib/common.sh. Its
# pathspec matches recursively (git's default '*' spans '/'), so a script added
# anywhere later is covered without re-touching the gate.
#
# The file set is `git ls-files --cached --others --exclude-standard`: tracked
# files PLUS untracked ones that are not gitignored. `--cached` alone made a
# brand-new script invisible to its own first `make check` — a false green until
# the commit that tracked it (Q432). So a scratch script you don't want linted
# has to be *gitignored*, not merely left untracked: write it under the
# gitignored tmp/ at the repo root, per the repo temp-file convention.
#
# Backs `make shellcheck`, mirrored by the `shellcheck` job in unit-test.yml —
# CI pins shellcheck v0.11.0; install that version locally so verdicts match
# (shellcheck's heuristics drift between releases).
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
# shellcheck source=scripts/lib/common.sh
source "$REPO_ROOT/scripts/lib/common.sh"

# --- file selection (asserted by shellcheck-scripts-test.sh) -----------------

# script_candidates — the git-known candidate scripts. The query and the
# existence/de-dupe filter it feeds are shell_candidates and select_present_files
# in scripts/lib/common.sh, shared with the errexit-prologue gate (Q1088).
script_candidates() {
	shell_candidates
}

# --- verdict cache (asserted by shellcheck-scripts-test.sh) ------------------
#
# A passing verdict is recorded under a key covering the script and every
# candidate it reaches through `# shellcheck source=` directives, because a
# sourced file's declarations are read only when that file is in the same
# invocation. So the key changes when any of them does, and a partial run
# passes each pending script's whole closure, keeping its verdict identical to
# the full run's. Only passes are recorded; a failing set re-runs every time.

# verdict_cache_dir — the machine-wide cache, shared by every worktree; prints
# nothing (no cache) on CI or with SHELLCHECK_CACHE=off.
verdict_cache_dir() {
	[[ -z "${CI:-}" && "${SHELLCHECK_CACHE:-}" != off ]] || return 0
	if [[ -n "${SHELLCHECK_CACHE_DIR:-}" ]]; then
		printf '%s\n' "$SHELLCHECK_CACHE_DIR"
		return 0
	fi
	case "$(uname -s)" in
		Darwin) printf '%s\n' "$HOME/Library/Caches/github-actions-gateway/shellcheck" ;;
		Linux) printf '%s\n' "${XDG_CACHE_HOME:-$HOME/.cache}/github-actions-gateway/shellcheck" ;;
	esac
}

# source_closures FILE... — for each FILE, print one line: FILE, a tab, then the
# space-separated candidates it reaches through a `# shellcheck source=`
# directive or a literal `source`/`.` path, transitively, itself included. Only
# FILEs count as candidates. Over-matching costs a cache miss, never a verdict.
source_closures() {
	awk '
		BEGIN { for (i = 1; i < ARGC; i++) { order[++n] = ARGV[i]; cand[ARGV[i]] = 1 } }
		match($0, /#[[:space:]]*shellcheck[[:space:]]+.*source=[^[:space:]]+/) {
			t = substr($0, RSTART, RLENGTH); sub(/.*source=/, "", t)
			edges[FILENAME] = edges[FILENAME] " " t
		}
		match($0, /^[[:space:]]*(source|\.)[[:space:]]+["\047]?[^"\047$[:space:];&|]+/) {
			t = substr($0, RSTART, RLENGTH); sub(/^[[:space:]]*(source|\.)[[:space:]]+["\047]?/, "", t)
			edges[FILENAME] = edges[FILENAME] " " t
		}
		function visit(f,   parts, i, k) {
			if (!(f in cand) || (f in seen)) return
			seen[f] = 1; out = out " " f
			k = split(edges[f], parts, " ")
			for (i = 1; i <= k; i++) visit(parts[i])
		}
		END {
			for (i = 1; i <= n; i++) {
				delete seen; out = ""
				visit(order[i])
				printf "%s\t%s\n", order[i], substr(out, 2)
			}
		}
	' "$@"
}

# verdict_keys VERSION FILE... — print "KEY<tab>FILE" per FILE, where KEY hashes
# VERSION with the content of every file in FILE's closure.
verdict_keys() {
	local version="$1"
	shift
	local -a files=("$@") shas=() lines=() names=() descs=() keys=() members=()
	local -A blob=()
	local i line member desc work
	# --stdin-paths resolves a relative path from the repo top, not from $PWD.
	mapfile -t shas <<<"$(printf "$PWD/%s\n" "${files[@]}" | git hash-object --stdin-paths)"
	(( ${#shas[@]} == ${#files[@]} )) || { echo "verdict_keys: hashed ${#shas[@]} of ${#files[@]} files" >&2; return 1; }
	for (( i = 0; i < ${#files[@]}; i++ )); do
		blob[${files[$i]}]="${shas[$i]}"
	done

	mapfile -t lines <<<"$(source_closures "$@")"
	work="$(mktemp -d)"
	for (( i = 0; i < ${#lines[@]}; i++ )); do
		line="${lines[$i]}"
		names+=("${line%%$'\t'*}")
		read -ra members <<<"${line#*$'\t'}"
		desc="$version"
		for member in "${members[@]}"; do
			desc+=$'\n'"$member ${blob[$member]}"
		done
		printf '%s\n' "$desc" >"$work/$i"
		descs+=("$work/$i")
	done
	mapfile -t keys <<<"$(printf '%s\n' "${descs[@]}" | git hash-object --stdin-paths)"
	rm -rf "$work"
	(( ${#keys[@]} == ${#names[@]} )) || { echo "verdict_keys: keyed ${#keys[@]} of ${#names[@]} files" >&2; return 1; }
	for (( i = 0; i < ${#names[@]}; i++ )); do
		printf '%s\t%s\n' "${keys[$i]}" "${names[$i]}"
	done
}

main() {
	cd "$REPO_ROOT"
	require_cmd shellcheck "https://github.com/koalaman/shellcheck#installing"

	# Command substitution, not a `while read < <(...)` loop: it keeps the
	# selection under `set -o pipefail`, so a failing `git ls-files` aborts the
	# gate instead of quietly reducing it to "no scripts to shellcheck".
	local selected files=()
	selected="$(script_candidates | select_present_files)"
	if [[ -n "$selected" ]]; then
		mapfile -t files <<<"$selected"
	fi

	if (( ${#files[@]} == 0 )); then
		echo "no scripts to shellcheck"
		return 0
	fi

	local cache
	cache="$(verdict_cache_dir)"
	if [[ -z "$cache" ]] || ! mkdir -p "$cache" 2>/dev/null; then
		echo "==> shellcheck ${#files[@]} script(s)"
		shellcheck "${files[@]}"
		return
	fi

	local version keyed closures
	version="$(shellcheck --version)"
	keyed="$(verdict_keys "$version" "${files[@]}")"
	closures="$(source_closures "${files[@]}")"

	local -A key_of=() run=()
	local -a hits=() members=()
	local key file rest member
	while IFS=$'\t' read -r key file; do
		key_of[$file]="$key"
	done <<<"$keyed"
	while IFS=$'\t' read -r file rest; do
		if [[ -e "$cache/${key_of[$file]}" ]]; then
			hits+=("$cache/${key_of[$file]}")
			continue
		fi
		read -ra members <<<"$rest"
		for member in "${members[@]}"; do
			run[$member]=1
		done
	done <<<"$closures"

	# Touching hits keeps the mtime prune below from evicting entries in use.
	(( ${#hits[@]} == 0 )) || touch "${hits[@]}"
	find "$cache" -type f -mtime +30 -delete 2>/dev/null || true

	local -a pending=()
	for file in "${files[@]}"; do
		[[ -n "${run[$file]:-}" ]] && pending+=("$file")
	done
	echo "==> shellcheck ${#pending[@]} of ${#files[@]} script(s), $(( ${#files[@]} - ${#pending[@]} )) cached in $cache"
	(( ${#pending[@]} == 0 )) && return 0

	shellcheck "${pending[@]}"
	for file in "${pending[@]}"; do
		: >"$cache/${key_of[$file]}"
	done
}

# Run main only when executed directly, so shellcheck-scripts-test.sh can source
# this file to exercise the pure selection helper without linting anything.
if [[ "${BASH_SOURCE[0]}" == "${0}" ]]; then
	main "$@"
fi
