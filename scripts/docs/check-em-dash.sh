#!/usr/bin/env bash
#
# check-em-dash.sh — enforce the em-dash density rule: per-file ceilings from
# the baseline, plus a diff ratchet over files changed since the `origin/main`
# merge-base (docs/development/documentation-standards.md § "Enforcing the
# em-dash rule"). The counting is devtools/docs/emdash, whose package comment
# says what it excludes; this script selects the files, the same set as
# check-doc-links.sh minus symlinks. With no base the gate degrades to the
# ceilings alone, unless EM_DASH_REQUIRE_BASE=1 makes that an error.
#
# Usage:
#   scripts/docs/check-em-dash.sh [--write] [--report]
# Options (for the test suite; defaults to the real file):
#   --baseline PATH   the per-file ceilings to check against
#   --base REV        the revision to ratchet against, in place of the merge-base
#
# Exits non-zero when any file gains em-dashes above its baseline ceiling, when a
# changed file over the rule gains any, or when a file with no ceiling is over
# the rule. Findings print as `file: message` (GitHub `::error::` annotations
# under CI).

set -euo pipefail
shopt -s inherit_errexit

# The baseline and the checker are resolved from this script's own location,
# not from the git root below: the root is whatever tree the gate is pointed
# at, which the test suite scopes to a throwaway repo.
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=scripts/lib/common.sh
source "$SCRIPT_DIR/../lib/common.sh"
DEVTOOLS_DIR="$SCRIPT_DIR/../../devtools"

BASELINE="$SCRIPT_DIR/em-dash-baseline.txt"
MODE="check"
BASE_REV=""

while (($# > 0)); do
    case "$1" in
    --write)
        MODE="write"
        ;;
    --report)
        MODE="report"
        ;;
    --baseline)
        BASELINE="$2"
        shift
        ;;
    --base)
        BASE_REV="$2"
        shift
        ;;
    *)
        printf 'check-em-dash.sh: unknown argument: %s\n' "$1" >&2
        exit 2
        ;;
    esac
    shift
done

REPO_ROOT="$(git rev-parse --show-toplevel 2>/dev/null || pwd)"
cd "$REPO_ROOT"

# Command substitution, not `mapfile < <(...)`: it keeps the selection under
# `set -o pipefail`, so a failing `git ls-files` aborts the gate instead of
# quietly reducing it to "no markdown files to check".
md_files=()
selected="$(git_candidates '*.md' ':!:**/vendor/**' ':!:vendor/**' |
    select_present_files | LC_ALL=C sort)"
if [[ -n "$selected" ]]; then
    mapfile -t md_files <<<"$selected"
fi

# Skip symlinks (e.g. AGENTS.md -> CLAUDE.md) so the target is counted once.
scan_files=()
for f in "${md_files[@]}"; do
    [[ -L "$f" ]] && continue
    scan_files+=("$f")
done

if ((${#scan_files[@]} == 0)); then
    echo "check-em-dash: no markdown files to check" >&2
    exit 0
fi

# resolve_base — print the revision the diff ratchet measures against, or
# nothing when there is none. `--base` wins; otherwise the origin/main
# merge-base. A base equal to HEAD is still a base: the comparison runs against
# the worktree, so it is what holds an uncommitted edit to the ratchet.
# Fails open with no merge-base, because a gate that went red whenever its
# inputs were missing would be turned off; EM_DASH_REQUIRE_BASE=1 makes the skip
# an error. Deliberately not keyed on `CI` (documentation-standards.md
# § "Enforcing the em-dash rule").
resolve_base() {
    local base
    if [[ -n "$BASE_REV" ]]; then
        base="$(git rev-parse --verify --quiet "${BASE_REV}^{commit}")" ||
            die "--base $BASE_REV does not resolve to a commit"
    elif ! base="$(git merge-base HEAD origin/main 2>/dev/null)" || [[ -z "$base" ]]; then
        [[ -z "${EM_DASH_REQUIRE_BASE:-}" ]] ||
            die "the em-dash diff ratchet could not measure: this job set EM_DASH_REQUIRE_BASE but there is no origin/main merge-base to compare against. This is a checkout fault, not a prose finding - no file is over the limit. Fix the job (fetch-depth: 0 plus a refs/heads/main fetch), not the docs."
        echo "check-em-dash: no origin/main merge-base - diff ratchet skipped, ceilings only" >&2
        return 0
    fi
    printf '%s\n' "$base"
}

# extract_base REV DIR — write each changed Markdown file as REV had it into
# DIR, under its repo-relative path. A path REV does not carry (added on this
# branch, or a rename's destination) is left absent, and the counter reads that
# as no base and leaves the file to its ceiling.
#
# Command substitution rather than `< <(...)` for the reason the file selection
# above uses it: a failing `git diff` aborts the gate instead of quietly
# reducing the ratchet to "nothing changed".
extract_base() {
    local rev="$1" dir="$2" changed f
    changed="$(git diff --name-only --diff-filter=d "$rev" -- '*.md' ':!:**/vendor/**' ':!:vendor/**')"
    [[ -n "$changed" ]] || return 0
    while IFS= read -r f; do
        [[ -n "$f" ]] || continue
        [[ -f "$f" && ! -L "$f" ]] || continue
        mkdir -p "$dir/$(dirname "$f")"
        git show "$rev:$f" >"$dir/$f" 2>/dev/null || rm -f "$dir/$f"
    done <<<"$changed"
}

# Built and exec'd rather than `go run` for the same reason check-doc-links.sh
# is: the counter's exit status IS the gate's verdict, and `go run` prints its
# own "exit status 1" line on top of the findings. devtools/ is outside the Go
# workspace, hence GOWORK=off — see docs/development/go-workspaces.md.
bin="$(devtool_bin "$DEVTOOLS_DIR" docs/emdash)"

case "$MODE" in
report)
    "$bin" -report "${scan_files[@]}"
    ;;
write)
    "$bin" -baseline "$BASELINE" -write-baseline "${scan_files[@]}"
    ;;
*)
    # An absent baseline holds every file to the rule itself, which is stricter
    # than the ratchet — a deleted baseline fails loudly rather than silently
    # disabling the gate.
    baseline_args=()
    if [[ -f "$BASELINE" ]]; then
        baseline_args=(-baseline "$BASELINE")
    fi
    base_args=()
    base="$(resolve_base)"
    if [[ -n "$base" ]]; then
        base_dir="$(mktemp -d)"
        trap 'rm -rf "$base_dir"' EXIT
        extract_base "$base" "$base_dir"
        base_args=(-base-dir "$base_dir")
    fi
    "$bin" "${baseline_args[@]}" "${base_args[@]}" "${scan_files[@]}"
    ;;
esac
