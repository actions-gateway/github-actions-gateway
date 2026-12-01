#!/usr/bin/env bash
#
# check-fixture-maintenance.sh — fail when a scripts/ suite's throwaway fixture
# repo spawned background git (docs/development/testing.md § "A fixture repo
# must not run background git").
#
# Usage: scripts/ci/check-fixture-maintenance.sh <trace-dir>
#   <trace-dir> holds one GIT_TRACE file per suite, written by run-parallel.sh
#   under RUN_PARALLEL_GIT_TRACE_DIR. Exits 2 when it is missing or no trace
#   carries any git at all, which would otherwise read as a clean tier.

set -euo pipefail
shopt -s inherit_errexit

if (( $# != 1 )); then
	printf 'usage: %s <trace-dir>\n' "${0##*/}" >&2
	exit 2
fi

trace_dir="$1"

if [[ ! -d "$trace_dir" ]]; then
	printf '%s: no trace directory at %s; is RUN_PARALLEL_GIT_TRACE_DIR still wired into the fan-out?\n' \
		"${0##*/}" "$trace_dir" >&2
	exit 2
fi

# Every spawn writes three trace lines; `run_command: git maintenance run` is
# the one that appears exactly once per spawn, so it is what gets counted.
SPAWN='run_command: git maintenance run'
# The evidence check. A suite that never runs git writes no trace file, and a
# tier where none of them did means the trace never reached any child.
EVIDENCE='trace: built-in: git'

traces=()
while IFS= read -r f; do
	traces+=("$f")
done < <(find "$trace_dir" -type f -name '*.trace' -print | sort)

if (( ${#traces[@]} == 0 )); then
	printf '%s: %s holds no *.trace file; the fan-out ran no child under GIT_TRACE\n' \
		"${0##*/}" "$trace_dir" >&2
	exit 2
fi

with_git=0
offenders=()
for f in "${traces[@]}"; do
	label="${f##*/}"
	label="${label%.trace}"
	if grep -qF -- "$EVIDENCE" "$f"; then
		with_git=$((with_git + 1))
	fi
	n="$(grep -cF -- "$SPAWN" "$f" || true)"
	if (( n > 0 )); then
		offenders+=("$label ($n spawn(s))")
	fi
done

if (( with_git == 0 )); then
	printf '%s: %d trace file(s), none recording a git command; GIT_TRACE reached no git\n' \
		"${0##*/}" "${#traces[@]}" >&2
	exit 2
fi

if (( ${#offenders[@]} > 0 )); then
	printf '%s: a fixture repo spawned background git maintenance\n' "${0##*/}" >&2
	printf '  %s\n' "${offenders[@]}" >&2
	printf 'Set git -C <repo> config maintenance.auto false at fixture creation in each suite above.\n' >&2
	printf 'Why it matters: docs/development/testing.md#a-fixture-repo-must-not-run-background-git\n' >&2
	exit 1
fi

printf '%s: no background git maintenance across %d suite(s), %d of which ran git\n' \
	"${0##*/}" "${#traces[@]}" "$with_git"
