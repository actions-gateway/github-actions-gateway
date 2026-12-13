#!/usr/bin/env bash
#
# Assertions for the oomreporter reason gate, against throwaway fixture repos
# holding copies of this tree's two files with one edit each: the red directions
# cannot be staged in this tree. Runs under `make check` (via `make scripts-test`).
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
# shellcheck source=scripts/lib/common.sh
source "$REPO_ROOT/scripts/lib/common.sh"

GATE="$REPO_ROOT/scripts/go/check-oomreporter-reasons.sh"
RULE=cmd/oomreporter/internal/rule/rule.go
WORDS=cmd/agc/internal/provisioner/oom_reason.go
LIMITS=cmd/agc/internal/provisioner/oom_reason_wait.go
WORK="$REPO_ROOT/tmp/check-oomreporter-reasons-test.$$"
trap 'rm -rf "$WORK"' EXIT INT TERM
mkdir -p "$WORK"

fails=0

# assert_gate WANT_RC DESCRIPTION [FILE FROM TO]... — a copy of this tree's files,
# with FROM replaced by TO in FILE, or FILE replaced by TO where FROM is `*`, for
# each triple; FROM must occur, so an edit that misses fails.
assert_gate() {
	local want="$1" desc="$2" dir="$WORK/${RANDOM}${RANDOM}" rc=0 out f file from to
	shift 2
	for f in "$RULE" "$WORDS" "$LIMITS"; do
		mkdir -p "$dir/$(dirname "$f")"
		cp "$REPO_ROOT/$f" "$dir/$f"
	done
	while (($# >= 3)); do
		file="$1" from="$2" to="$3"
		shift 3
		if ! FROM="$from" TO="$to" python3 -c '
import os, sys
p = sys.argv[1]; s = open(p).read(); a = os.environ["FROM"]
if a == "*": s, a = a, a
if a not in s: sys.exit(1)
open(p, "w").write(s.replace(a, os.environ["TO"], 1))' "$dir/$file"; then
			printf 'FAIL: %s: fixture edit found no %q in %s\n' "$desc" "$from" "$file" >&2
			fails=$((fails + 1))
			return
		fi
	done
	git -C "$dir" init -q .
	out="$(cd "$dir" && "$GATE" 2>&1)" || rc=$?
	die_if_killed "$desc" "$rc" "$want"
	if [[ "$rc" != "$want" ]]; then
		printf 'FAIL: %s: want exit %s, got %s\n%s\n' "$desc" "$want" "$rc" "$out" >&2
		fails=$((fails + 1))
	fi
}

assert_gate 0 "the two sides agree"
assert_gate 1 "the reporter adds a reason" "$RULE" \
	'	NoAgent Reason = "NoAgent"' $'\tNoAgent Reason = "NoAgent"\n\tMemcgLimit Reason = "MemcgLimit"'
assert_gate 1 "the reporter renames a reason" "$RULE" 'PodLimit Reason = "PodLimit"' 'PodLimit Reason = "PodSpecLimit"'
assert_gate 1 "the reporter renames a log reason" "$RULE" '"LogNodeLimit"' '"KernelNodeLimit"'
assert_gate 1 "the AGC adds a reason" "$WORDS" \
	'	"PodLimit":' $'\t"MemcgLimit": "a limit",\n\t"PodLimit":'
assert_gate 1 "the AGC renames a reason" "$WORDS" '"SliceLimit":' '"SlicesLimit":'
assert_gate 1 "the AGC drops a reason" "$WORDS" $'\t"LogPodsLimit":' $'\t// "LogPodsLimit":'
assert_gate 1 "the AGC changes a constant a key names" "$WORDS" 'oomReasonNoAgent = "NoAgent"' 'oomReasonNoAgent = "NoReporter"'
assert_gate 1 "the AGC drops a limit" "$LIMITS" '"NodeLimit": true, ' ''
assert_gate 1 "the AGC adds a limit" "$LIMITS" '"PodLimit": true,' '"PodLimit": true, "LogPodLimit": true,'
assert_gate 1 "both sides add a limit, and nobody its log reason" \
	"$RULE" '	NoAgent Reason = "NoAgent"' $'\tNoAgent Reason = "NoAgent"\n\tFooLimit Reason = "FooLimit"' \
	"$RULE" 'case ContainerLimit, PodLimit,' 'case FooLimit, ContainerLimit, PodLimit,' \
	"$WORDS" '	"PodLimit":' $'\t"FooLimit": "a limit",\n\t"PodLimit":' \
	"$LIMITS" '"PodLimit": true,' '"PodLimit": true, "FooLimit": true,'
assert_gate 0 "both sides add a limit, and the AGC its log reason, which Log derives" \
	"$RULE" '	NoAgent Reason = "NoAgent"' $'\tNoAgent Reason = "NoAgent"\n\tFooLimit Reason = "FooLimit"' \
	"$RULE" 'case ContainerLimit, PodLimit,' 'case FooLimit, ContainerLimit, PodLimit,' \
	"$WORDS" '	"PodLimit":' $'\t"FooLimit": "a limit",\n\t"LogFooLimit": "a limit, by the log",\n\t"PodLimit":' \
	"$LIMITS" '"PodLimit": true,' '"PodLimit": true, "FooLimit": true,'
assert_gate 2 "the reporter converts a reason" "$RULE" \
	'	NoAgent Reason = "NoAgent"' $'\tNoAgent Reason = "NoAgent"\n\tEvicted = Reason("Evicted")'
assert_gate 2 "the reporter declares a reason untyped" "$RULE" \
	'	NoAgent Reason = "NoAgent"' $'\tNoAgent Reason = "NoAgent"\n\tEvicted = "Evicted"'
assert_gate 2 "no reason to read in the reporter" "$RULE" '*' $'package rule\n\ntype Reason string\n'
assert_gate 2 "no words map in the AGC" "$WORDS" 'var oomReasonWords = ' 'var oomWords = '

if ((fails > 0)); then
	echo "$fails oomreporter reason gate assertion(s) failed" >&2
	exit 1
fi
echo "all oomreporter reason gate assertions passed"
