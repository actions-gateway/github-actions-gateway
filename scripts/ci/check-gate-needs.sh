#!/usr/bin/env bash
#
# Reconcile every `*-gate` aggregator job's `needs:` with its workflow's job ids:
# each job whose id ends `-gate` must `needs:` every other job in its workflow
# that is not itself a `-gate`. A job left out runs and reports red while the
# required check stays green; see docs/development/testing.md § "Path-gated
# workflows: verify the heavy gates actually ran".
#
# Exits 2 on a workflow directory that resolved to no files, on a tree with no
# `-gate` job, and on a file that is present and unreadable. A file that
# vanished between the listing and the open is skipped: the directory is
# unlocked, so this gate races every writer of it.
#
# Usage: check-gate-needs.sh [--dir <workflows dir>]
set -euo pipefail
shopt -s inherit_errexit

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"
# shellcheck source=scripts/lib/common.sh
source "$REPO_ROOT/scripts/lib/common.sh"

WF_DIR="$REPO_ROOT/.github/workflows"
while (($# > 0)); do
	case "$1" in
	--dir)
		WF_DIR="$2"
		shift 2
		;;
	*)
		printf 'check-gate-needs: unknown argument %s\n' "$1" >&2
		exit 2
		;;
	esac
done

# A job a gate deliberately does not wait on. An entry must say why: the whole
# value of this gate is that the list cannot grow silently, so an exemption
# belongs in the diff where a reviewer meets it. Format is
# `<workflow.yml>:<gate job>:<job id>`.
EXEMPT=(
	# Runs AFTER the gate on scheduled runs only, to file an issue from its
	# result; waiting on it would make the gate depend on its own reporter.
	security-scan.yml:security-scan-gate:report
)

# Overridable so the suite can drive the read failures below without racing a
# real writer (cf. ACTIONLINT in actionlint-workflows.sh).
PATHFILTERS_BIN="${PATHFILTERS_BIN:-}"

ensure_pathfilters() {
	[[ -n "$PATHFILTERS_BIN" ]] && return 0
	PATHFILTERS_BIN="$(devtool_bin "$REPO_ROOT/devtools" ci/pathfilters)"
}

is_exempt() {
	local key="$1" e
	for e in ${EXEMPT[@]+"${EXEMPT[@]}"}; do
		[[ "$e" == "$key" ]] && return 0
	done
	return 1
}

main() {
	if [[ ! -d "$WF_DIR" ]]; then
		printf 'check-gate-needs: %s is not a directory, so this gate would check nothing\n' "$WF_DIR" >&2
		exit 2
	fi
	ensure_pathfilters

	local -a workflows=()
	local f
	for f in "$WF_DIR"/*.yml "$WF_DIR"/*.yaml; do
		[[ -f "$f" ]] && workflows+=("$f")
	done
	if ((${#workflows[@]} == 0)); then
		printf 'check-gate-needs: no workflows under %s, so this gate would check nothing\n' "$WF_DIR" >&2
		exit 2
	fi

	local errors=0 gates_seen=0 pairs=0 vanished=0
	for f in "${workflows[@]}"; do
		local base parsed
		base="$(basename "$f")"
		parsed="$("$PATHFILTERS_BIN" jobs "$f")" || {
			# The directory is not locked, so the listing above and this open
			# are two reads of a tree any other process may be writing: a file
			# the glob returned can be gone by the time it is opened.
			# A path that no longer exists is skipped; every other read failure
			# is still fatal, because an unparseable workflow must never read
			# as one that was checked.
			if [[ ! -e "$f" ]]; then
				vanished=$((vanished + 1))
				continue
			fi
			printf 'check-gate-needs: could not read the jobs of %s\n' "$base" >&2
			exit 2
		}
		[[ -z "$parsed" ]] && continue

		# Job ids in document order, and each job's needs as one space-padded
		# string so a substring test cannot match a prefix of another id.
		local ids needs_of
		ids="$(awk -F'\t' '!seen[$1]++ { print $1 }' <<<"$parsed")"
		local gate
		while read -r gate; do
			[[ "$gate" == *-gate ]] || continue
			gates_seen=$((gates_seen + 1))
			needs_of=" $(awk -F'\t' -v g="$gate" '$1==g && $2!="" { printf "%s ", $2 }' <<<"$parsed")"
			local job
			while read -r job; do
				[[ -z "$job" || "$job" == "$gate" || "$job" == *-gate ]] && continue
				pairs=$((pairs + 1))
				if [[ "$needs_of" == *" $job "* ]]; then
					continue
				fi
				if is_exempt "$base:$gate:$job"; then
					continue
				fi
				printf 'check-gate-needs: %s: job %s is not in the needs of %s, so it can report red while the required check reports green\n' \
					"$base" "$job" "$gate" >&2
				errors=$((errors + 1))
			done <<<"$ids"
		done <<<"$ids"
	done

	# Ahead of the refusals below: a run where every file vanished trips the
	# no-gate one, and this count is what explains it.
	if ((vanished > 0)); then
		printf 'check-gate-needs: %d file(s) disappeared between the listing and the open and were skipped\n' \
			"$vanished" >&2
	fi
	if ((gates_seen == 0)); then
		printf 'check-gate-needs: no *-gate job found under %s, so this gate would check nothing\n' "$WF_DIR" >&2
		exit 2
	fi
	if ((errors > 0)); then
		printf '\nAdd the job to that gate'"'"'s needs list. Branch protection names the gate and never the jobs, so a job the gate does not wait on blocks nothing (Q845, Q856).\n' >&2
		exit 1
	fi
	printf 'check-gate-needs: ok (%d gate job(s) waiting on %d sibling job(s))\n' "$gates_seen" "$pairs"
}

main
