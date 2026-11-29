#!/usr/bin/env bash
#
# Unit tests for scripts/ci/run-parallel.sh — the fan-out behind `make check`,
# `make status-gates` and `make scripts-test`.
#
# The load-bearing claim is that a failure is attributable, and attributable to
# the right thing: output stays labeled, every pid is waited so a red suite is
# never collateral from a sibling, and the summary carries each failure's exit
# status. The status is what tells an assertion failure (small rc) apart from a
# command the kernel killed (128+n; 137 is the OOM killer's) or one that was
# never found (127). Five flakes in this family went undiagnosed while the
# summary named only a label.
#
# The status also decides the verdict: a signal death is reported under KILLED
# and exits with its own 128+n status, because it reached no verdict and is not
# a defect to go and read. The cases below pin both halves, since
# silencing a kill and calling it a failure are both wrong.
#
# Wall time is the second claim: a fan-out's total is its slowest member,
# so every run reports per-label seconds slowest-first. The timing sits inside
# the same subshell whose exit status `wait` collects, so the cases below pin
# that it costs no verdict — a failure, a kill and a missing command each keep
# their status while gaining a duration.
#
# Runs under `make check` (via `make scripts-test`) and the CI shellcheck job.
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
# shellcheck source=scripts/lib/common.sh
source "$REPO_ROOT/scripts/lib/common.sh"
cd "$REPO_ROOT"
RP="$REPO_ROOT/scripts/ci/run-parallel.sh"
# Every case below except the history section runs without one, so none of
# them reads or rewrites the machine's real history file.
export RUN_PARALLEL_HISTORY=off

fails=0
out=""
rc=0

# rp SPEC... — run the fan-out, capturing merged output and exit code.
rp() {
	rc=0
	out="$("$RP" "$@" 2>&1)" || rc=$?
}

# want NAME PATTERN — assert the captured output matched an extended regexp.
want() {
	local name="$1" pattern="$2"
	if grep -Eq -- "$pattern" <<<"$out"; then
		printf 'ok   %-42s\n' "$name"
	else
		printf 'FAIL %-42s no match for /%s/\n%s\n' "$name" "$pattern" "$out" >&2
		fails=$((fails + 1))
	fi
}

# want_no NAME PATTERN — assert the captured output did NOT match.
want_no() {
	local name="$1" pattern="$2"
	if grep -Eq -- "$pattern" <<<"$out"; then
		printf 'FAIL %-42s unexpected match for /%s/\n%s\n' "$name" "$pattern" "$out" >&2
		fails=$((fails + 1))
	else
		printf 'ok   %-42s\n' "$name"
	fi
}

# want_rc NAME WANT — assert the fan-out's own exit code.
want_rc() {
	local name="$1" want="$2"
	die_if_killed "$name" "$rc" "$want"
	if [[ "$rc" == "$want" ]]; then
		printf 'ok   %-42s rc=%s\n' "$name" "$rc"
	else
		printf 'FAIL %-42s want rc=%s got rc=%s\n%s\n' "$name" "$want" "$rc" "$out" >&2
		fails=$((fails + 1))
	fi
}

# An all-passing run is silent about failure and exits 0.
rp "a:true" "b:true"
want_rc 'all commands pass' 0
want_no 'a passing run names no failure' 'FAILED'

# Output stays attributable to its command.
rp "alpha:echo hello" "beta:echo world"
want 'output is labeled per command' '^\[alpha\] hello$'
want 'a second command keeps its own label' '^\[beta\] world$'

# stderr is captured and labeled too, not lost.
rp "noisy:sh -c 'echo oops >&2'"
want 'stderr is labeled, not dropped' '^\[noisy\] oops$'

# A failure names the label AND the exit status. Without the status,
# an assertion failure and a killed command read identically.
rp "ok-one:true" "boom:sh -c 'exit 3'"
want_rc 'one failure fails the fan-out' 1
want 'a failure names its label' 'FAILED:.*boom'
want 'a failure reports its exit status' 'boom \(exit 3\)'
want_no 'a passing sibling is not reported' 'ok-one \(exit'

# A command the kernel kills is reported as a signal, not as an assertion
# failure. 137 (SIGKILL) is what an OOM kill looks like in a labeled log.
rp "killed:sh -c 'kill -9 \$\$'"
want_rc 'a kill exits with the killed status' 137
want 'a signal death is named as a signal' 'KILLED:.*killed \(signal 9, exit 137\)'
want_no 'a kill is not counted as a failure' 'FAILED'
want 'the summary says a kill is not a gate failure' 'not a gate failure'

# SIGTERM under host contention. An external kill must not
# read as a real gate failure, and must not vanish from the output either.
rp "term:sh -c 'kill -15 \$\$'"
want_rc 'a SIGTERM kill exits 143, not 1' 143
want 'a SIGTERM kill is named as signal 15' 'KILLED:.*term \(signal 15, exit 143\)'
want_no 'a SIGTERM kill is not counted as a failure' 'FAILED'

# A verdict outranks a kill: something reached a bad verdict, so the fan-out
# exits 1 — and the kill is still reported beside it.
rp "boom:sh -c 'exit 3'" "killed:sh -c 'kill -9 \$\$'"
want_rc 'a real failure beside a kill exits 1' 1
want 'the failure is reported' 'FAILED:.*boom \(exit 3\)'
want 'the kill is reported beside it' 'KILLED:.*killed \(signal 9, exit 137\)'

# Two kills exit with the first status, and the second is still reported. This
# also pins that the first-kill bookkeeping survives `set -e`.
rp "first:sh -c 'kill -15 \$\$'" "second:sh -c 'kill -9 \$\$'"
want_rc 'two kills exit with the first status' 143
want 'a second kill is reported too' 'KILLED:.*second \(signal 9, exit 137\)'

# 128 is not a signal death: git spends it on any fatal error, which is what
# a fixture repo's temp-file failure looks like. It stays a primary failure, so
# the split is rc > 128 rather than rc >= 128.
rp "gitfatal:sh -c 'exit 128'"
want_rc 'exit 128 still fails the fan-out' 1
want 'exit 128 is a failure, not a kill' 'FAILED:.*gitfatal \(exit 128\)'
want_no 'exit 128 is not reported as a kill' 'KILLED'

# 127 is a missing command, not a failing one — the distinction a bare label
# also erased.
rp "absent:this-command-does-not-exist-q703"
want 'a missing command reports 127' 'absent \(exit 127\)'

# Every pid is waited, so a red suite is never collateral from a sibling — a
# claim reading the source cannot settle. The later command
# outlives the earlier failure, so its status is reported only if the wait loop
# keeps going past one. Asserting a survivor's side effect instead would prove
# nothing: the EXIT trap kills the wrapper subshells, not the commands under
# them, so an abandoned sibling still finishes and still writes its output.
rp "early:sh -c 'exit 2'" "late:sh -c 'sleep 0.5; exit 4'"
want_rc 'a sibling failure fails the fan-out' 1
want 'the first failure is named' 'early \(exit 2\)'
want 'a failure after it is still waited for' 'late \(exit 4\)'

# A command may contain colons; only the first splits label from command.
rp "colon:sh -c 'echo a:b:c'"
want 'only the first colon splits the spec' '^\[colon\] a:b:c$'

# No arguments is a usage error, not a silent success.
rp
want_rc 'no arguments exits non-zero' 1
want 'no arguments prints usage' 'usage:'

# want_order NAME FIRST SECOND — assert FIRST's line precedes SECOND's. grep is
# line-oriented, so an ordering claim cannot be written as one pattern.
want_order() {
	local name="$1" first="$2" second="$3" a b
	# `|| true` on each: a pattern that matches nothing is this assertion's own
	# failure to report, not a reason for `set -e` to abandon the suite.
	a="$(grep -En -- "$first" <<<"$out" | head -1 | cut -d: -f1 || true)"
	b="$(grep -En -- "$second" <<<"$out" | head -1 | cut -d: -f1 || true)"
	if [[ -n "$a" && -n "$b" ]] && (( a < b )); then
		printf 'ok   %-42s\n' "$name"
	else
		printf 'FAIL %-42s /%s/ at %s should precede /%s/ at %s\n%s\n' \
			"$name" "$first" "${a:-none}" "$second" "${b:-none}" "$out" >&2
		fails=$((fails + 1))
	fi
}

# A fan-out that times nothing lets a slow gate hide behind its label, so
# every run reports each label's wall time.
# The seconds are asserted as ranges, not exact values: the duration truncates
# both endpoints, so a command spanning a second boundary reports one more.
# Every bound is a floor and none a ceiling: the timed span wraps four forks and
# a pipeline teardown, so an upper bound asserts host load rather than the
# runner. Hence `slow`'s alternation over a plain `[3-9][0-9]*`, which
# would reject the two-digit duration a contended host reports.
rp "quick:true" "mid:sleep 1" "slow:sleep 3"
want_rc 'a timed run still exits 0' 0
want 'the run reports wall time' 'wall time, slowest first'
want 'a slow command reports its seconds' '^\[run-parallel\] +([3-9]|[1-9][0-9]+)s +slow$'
want 'a fast command is reported too' '^\[run-parallel\] +[0-9]+s +quick$'
want 'the run reports its own elapsed time' 'elapsed [0-9]+s across 3 command\(s\)'

# Slowest first, so the member setting the fan-out's total is the first line
# read. Ordering is by duration, not spawn order: the three are passed fastest
# first and come back reversed. The claim runs between the two sleepers —
# ordering `quick` would rest on fork overhead staying under a sibling's — and
# their two-second gap is the margin a flip has to cross.
want_order 'the slowest command is listed first' '[0-9]+s +slow$' '[0-9]+s +mid$'

# The trap this change had to avoid: the timing sits inside the same subshell
# whose status `wait` collects, so a bookkeeping step that swallowed the status
# would turn every gate green. A failure stays red, named, and exact.
rp "timed-ok:true" "timed-boom:sh -c 'sleep 1; exit 3'"
want_rc 'timing does not swallow a failure' 1
want 'a timed failure keeps its exit status' 'FAILED:.*timed-boom \(exit 3\)'
want 'a timed failure still reports its seconds' '^\[run-parallel\] +[1-9][0-9]*s +timed-boom$'
want_order 'the failure summary follows the timing' 'wall time, slowest first' 'FAILED:'

# A kill keeps its 128+n status too, and still reports the time it spent before
# the signal arrived.
rp "timed-kill:sh -c 'sleep 1; kill -9 \$\$'"
want_rc 'timing does not swallow a kill' 137
want 'a killed command is still named a kill' 'KILLED:.*timed-kill \(signal 9, exit 137\)'
want 'a killed command still reports its seconds' '^\[run-parallel\] +[1-9][0-9]*s +timed-kill$'

# A missing command has no wall time worth reading, but dropping it from the
# block would make the timing disagree with the failure summary about what ran.
rp "absent-timed:this-command-does-not-exist-q819"
want 'a missing command still appears in the timing' '^\[run-parallel\] +[0-9]+s +absent-timed$'

# RUN_PARALLEL_JOBS caps how many commands run at once. Each child counts
# the live markers it can see and records the figure, so the cap is asserted on
# observed concurrency rather than on wall time, which a loaded host stretches.
# The ceiling is exact and host-independent: a child removes its marker before
# it exits, and the parent frees a slot only after the exit, so a working cap
# can never show a count above itself.
CAP_DIR="$REPO_ROOT/tmp/run-parallel-test-cap.$$"
rm -rf "$CAP_DIR"
mkdir -p "$CAP_DIR"
# Cleaned up by the trace section's EXIT trap below.
# $$ is the child's own `bash -c`, so each marker is distinct.
counted="d=$CAP_DIR; touch \"\$d/\$\$.live\"; set -- \"\$d\"/*.live; echo \$# >> \"\$d/seen\"; sleep SECS; rm -f \"\$d/\$\$.live\""
# cap_run SECS SPEC-PREFIX... — run four counting children under the current
# RUN_PARALLEL_JOBS and report the peak count any of them saw.
cap_run() {
	local secs="$1" probe
	probe="${counted//SECS/$secs}"
	rm -f "$CAP_DIR/seen"
	rp "w:$probe" "x:$probe" "y:$probe" "z:$probe"
	peak="$(sort -n "$CAP_DIR/seen" | tail -1)"
}
want_peak() {
	local name="$1" op="$2" bound="$3" hit=0
	case "$op" in
		'<=') [[ -n "$peak" ]] && (( peak <= bound )) && hit=1 ;;
		'>=') [[ -n "$peak" ]] && (( peak >= bound )) && hit=1 ;;
		'==') [[ -n "$peak" ]] && (( peak == bound )) && hit=1 ;;
	esac
	if (( hit )); then
		printf 'ok   %-42s peak=%s\n' "$name" "$peak"
	else
		printf 'FAIL %-42s want peak %s %s, got %s\n%s\n' "$name" "$op" "$bound" "${peak:-none}" "$out" >&2
		fails=$((fails + 1))
	fi
}

RUN_PARALLEL_JOBS=2 cap_run 1
want_rc 'a capped run still exits 0' 0
want_peak 'a cap bounds observed concurrency' '<=' 2
want 'a capped run still runs every command' 'elapsed [0-9]+s across 4 command\(s\)'

# Unset means unbounded, which is what every fan-out did before the cap existed.
# A floor of 2 is the weakest reading that separates it from a cap of 1: four
# children spawned within milliseconds and each alive for 3 s must overlap
# unless the host stretches four forks past that, the same margin the
# slowest-first case above rests on. `env -u` because this suite runs inside
# `make scripts-test`, which may itself be capped.
rc=0
out="$(env -u RUN_PARALLEL_JOBS "$RP" "w:${counted//SECS/3}" "x:${counted//SECS/3}" "y:${counted//SECS/3}" "z:${counted//SECS/3}" 2>&1)" || rc=$?
peak="$(sort -n "$CAP_DIR/seen" | tail -1)"
want_rc 'an uncapped run exits 0' 0
want_peak 'unset runs commands concurrently' '>=' 2
RUN_PARALLEL_JOBS=1 cap_run 0
want_peak 'a cap of 1 serializes' '==' 1

# The width is announced BEFORE the first spawn, so a run its job timeout
# cancels mid-fan-out still says what it ran at — the summary never
# prints in that case, and the width is the first thing the cancelled log is
# read for. Both directions, because a capped run reporting "unbounded" and an
# uncapped one reporting a cap are each a wrong answer to the only question
# that log can still be asked.
RUN_PARALLEL_JOBS=3 rp "a:true" "b:true"
want 'a capped run announces its width' '^\[run-parallel\] 2 command\(s\), at most 3 at once$'
want_no 'a capped run is not called unbounded' 'unbounded'

rc=0
out="$(env -u RUN_PARALLEL_JOBS "$RP" "a:true" "b:true" 2>&1)" || rc=$?
want 'an uncapped run announces unbounded' '^\[run-parallel\] 2 command\(s\), unbounded$'
want_no 'an uncapped run announces no cap' 'at most'

# The queue keeps draining past a failure and past a kill, each keeping its own
# classification: a cap changes when a command starts, never whether it runs or
# how its status is read.
RUN_PARALLEL_JOBS=1 rp "early:sh -c 'exit 3'" "killed:sh -c 'kill -9 \$\$'" "after:echo survived"
want_rc 'a capped failure beside a kill exits 1' 1
want 'a capped failure keeps its status' 'FAILED:.*early \(exit 3\)'
want 'a capped kill keeps its signal' 'KILLED:.*killed \(signal 9, exit 137\)'
want 'a command queued behind a failure still runs' '^\[after\] survived$'

# A value that is not a count is a usage error, not a silent fall-back to
# unbounded — the one reading that would hide a typo in a Makefile.
RUN_PARALLEL_JOBS=two rp "a:true"
want_rc 'a non-integer cap is rejected' 1
want 'a non-integer cap names the variable' 'RUN_PARALLEL_JOBS must be a non-negative integer'

# RUN_PARALLEL_GIT_TRACE_DIR gives each child its own GIT_TRACE, so a fan-out
# doubles as the measurement behind check-fixture-maintenance.sh. Both
# directions: unset must leave GIT_TRACE alone, because the trace is opt-in and a
# child that inherits one silently is a behaviour change to every gate. The file
# is named for the label, which is what makes a finding attributable to a suite.
TRACE_DIR="$REPO_ROOT/tmp/run-parallel-test-traces.$$"
rm -rf "$TRACE_DIR"
mkdir -p "$TRACE_DIR"
trap 'rm -rf "$TRACE_DIR" "$CAP_DIR"' EXIT

rc=0
out="$(RUN_PARALLEL_GIT_TRACE_DIR="$TRACE_DIR" "$RP" \
	"alpha:git rev-parse --show-toplevel" "beta:git rev-parse --show-toplevel" 2>&1)" || rc=$?
want_rc 'a traced fan-out still reports its own verdict' 0
for label in alpha beta; do
	if [[ -s "$TRACE_DIR/$label.trace" ]]; then
		printf 'ok   %-42s\n' "GIT_TRACE reaches the $label child"
	else
		printf 'FAIL %-42s no trace at %s\n' "GIT_TRACE reaches the $label child" \
			"$TRACE_DIR/$label.trace" >&2
		fails=$((fails + 1))
	fi
done
if grep -q 'rev-parse' "$TRACE_DIR/alpha.trace" 2>/dev/null; then
	printf 'ok   %-42s\n' 'the trace records the child'"'"'s own git'
else
	printf 'FAIL %-42s alpha.trace does not record the git it ran\n' \
		'the trace records the child'"'"'s own git' >&2
	fails=$((fails + 1))
fi

# The dir is not inherited past one level. A nested fan-out that re-pointed
# GIT_TRACE at its own labels would file a suite's git under a name that is not a
# suite and never write the suite's own file at all, so the outer trace must
# survive the inner run (measured before the fix: the git landed in inner.trace
# and suite-x.trace was never created).
rm -rf "$TRACE_DIR"
mkdir -p "$TRACE_DIR"
rc=0
out="$(RUN_PARALLEL_GIT_TRACE_DIR="$TRACE_DIR" "$RP" \
	"outer:$RP 'inner:git rev-parse --show-toplevel'" 2>&1)" || rc=$?
want_rc 'a nested fan-out still reports its verdict' 0
if [[ -s "$TRACE_DIR/outer.trace" ]] && grep -q 'rev-parse' "$TRACE_DIR/outer.trace"; then
	printf 'ok   %-42s\n' "a nested run's git stays in the outer trace"
else
	printf 'FAIL %-42s outer.trace missing or empty of the nested git\n' \
		"a nested run's git stays in the outer trace" >&2
	fails=$((fails + 1))
fi
if [[ -e "$TRACE_DIR/inner.trace" ]]; then
	printf 'FAIL %-42s the inner label claimed a trace of its own\n' \
		'a nested fan-out writes no trace of its own' >&2
	fails=$((fails + 1))
else
	printf 'ok   %-42s\n' 'a nested fan-out writes no trace of its own'
fi

# Unset: the runner writes nothing and changes nothing. GIT_TRACE is asserted
# unchanged rather than empty, because this suite runs as a traced child of
# `make scripts-test` and inherits one there — asserting empty would pass
# standalone and fail under the gate, which is how this case was found.
rm -rf "$TRACE_DIR"
mkdir -p "$TRACE_DIR"
rp "gamma:printf 'GIT_TRACE=[%s]\\n' \"\${GIT_TRACE:-}\""
want 'an untraced child inherits GIT_TRACE unchanged' \
	"^\\[gamma\\] GIT_TRACE=\\[${GIT_TRACE:-}\\]$"
if [[ -z "$(ls -A "$TRACE_DIR")" ]]; then
	printf 'ok   %-42s\n' 'no trace dir set writes no trace'
else
	printf 'FAIL %-42s wrote %s\n' 'no trace dir set writes no trace' \
		"$(ls -A "$TRACE_DIR")" >&2
	fails=$((fails + 1))
fi

# The exit trap signals only children still running. A reaped child's
# pid is free for reuse, and one fan-out of `make scripts-test` measured the host
# wrapping the whole pid space before it exited, so signalling the list it
# spawned sends SIGTERM to whatever process holds those pids now. An exported
# `kill` function shadows the builtin inside the runner and logs every call,
# with whether its target still existed.
KILL_LOG="$REPO_ROOT/tmp/run-parallel-test-kills.$$"
trap 'rm -rf "$TRACE_DIR" "$CAP_DIR" "$KILL_LOG" "$KILL_LOG.started" "$KILL_LOG.out"' EXIT
# shellcheck disable=SC2329 # reached through `export -f`, inside the runner.
kill() {
	local state=live
	ps -p "${!#}" >/dev/null 2>&1 || state=gone
	printf '%s %s\n' "$*" "$state" >>"$KILL_LOG"
	builtin kill "$@"
}
export KILL_LOG
export -f kill

: >"$KILL_LOG"
rp "a:true" "b:true"
want_rc 'a finished fan-out still exits 0' 0
if [[ -s "$KILL_LOG" ]]; then
	printf 'FAIL %-42s signalled reaped pid(s): %s\n' 'a finished fan-out signals no reaped pid' \
		"$(tr '\n' ' ' <"$KILL_LOG")" >&2
	fails=$((fails + 1))
else
	printf 'ok   %-42s\n' 'a finished fan-out signals no reaped pid'
fi

# The other direction: a TERM to the runner still reaches a child that is running.
# One long child only: a short one can exit between cleanup's `jobs -rp` read and
# its kill, which is harmless and would make the liveness check below flake.
: >"$KILL_LOG"
"$RP" "slow:touch '$KILL_LOG.started'; sleep 5" >"$KILL_LOG.out" 2>&1 &
runner=$!
for ((i = 0; i < 600; i++)); do
	[[ -e "$KILL_LOG.started" ]] && break
	sleep 0.1
done
builtin kill -TERM "$runner"
rc=0
wait "$runner" || rc=$?
out="$(<"$KILL_LOG.out")"
# The runner itself was signalled, so it reports a kill rather than a failure.
want_rc 'a TERM to the runner exits 143' 143
want 'a TERM to the runner is named as such' 'received signal 15 \(exit 143\).*runner itself was signalled'
if [[ -s "$KILL_LOG" ]]; then
	printf 'ok   %-42s\n' 'a TERM still signals a running child'
else
	printf 'FAIL %-42s kill log: %s\n' 'a TERM still signals a running child' \
		"$(tr '\n' ' ' <"$KILL_LOG")" >&2
	fails=$((fails + 1))
fi
# A cleanup filtered on idx_of alone and run from both the TERM and EXIT traps
# signals the child a second time after bash has reaped it.
if grep -q ' gone$' "$KILL_LOG"; then
	printf 'FAIL %-42s kill log: %s\n' 'a TERM signals no pid already gone' \
		"$(tr '\n' ' ' <"$KILL_LOG")" >&2
	fails=$((fails + 1))
else
	printf 'ok   %-42s\n' 'a TERM signals no pid already gone'
fi
export -n -f kill
unset -f kill

# RUN_PARALLEL_HISTORY: a capped run starts the slowest recorded label first and
# an unrecorded one ahead of all of them, and records every label it ran. CI
# turns history off, so these cases clear it to run the same on a runner.
HIST="$REPO_ROOT/tmp/run-parallel-test-history.$$"
trap 'rm -rf "$TRACE_DIR" "$CAP_DIR" "$KILL_LOG" "$KILL_LOG.started" "$KILL_LOG.out" "$HIST"' EXIT
printf 'slow\t50\nmid\t10\nfast\t1\nabsent\t7\n' >"$HIST"
CI='' RUN_PARALLEL_HISTORY="$HIST" RUN_PARALLEL_JOBS=1 rp "fast:echo ran" "mid:echo ran" "slow:echo ran" "new:echo ran"
want_rc 'a reordered run still exits 0' 0
want 'a reordered run says so' 'at most 1 at once, slowest first from '
want_order 'an unrecorded label starts first' '^\[new\] ran$' '^\[slow\] ran$'
want_order 'the slowest recorded label starts next' '^\[slow\] ran$' '^\[mid\] ran$'
want_order 'the fastest recorded label starts last' '^\[mid\] ran$' '^\[fast\] ran$'
expect_history() {
	local name="$1" want="$2" got
	got="$(cut -f1 "$HIST" | LC_ALL=C sort | paste -sd ' ' -)"
	if [[ "$got" == "$want" ]]; then
		printf 'ok   %-42s\n' "$name"
	else
		printf 'FAIL %-42s want labels [%s], got [%s]\n' "$name" "$want" "$got" >&2
		fails=$((fails + 1))
	fi
}
expect_history 'history records this run and keeps the rest' 'absent fast mid new slow'
if grep -qx $'slow\t50' "$HIST"; then
	printf 'FAIL %-42s slow kept its old 50s\n' 'history takes the newest time' >&2
	fails=$((fails + 1))
else
	printf 'ok   %-42s\n' 'history takes the newest time'
fi

# Uncapped, every command starts at once, so there is nothing to reorder.
CI='' RUN_PARALLEL_HISTORY="$HIST" RUN_PARALLEL_JOBS=0 rp "a:echo ran"
want_no 'an unbounded run does not reorder' 'at once, slowest first'

# A label carrying a newline splits into two lines on its way through the sort,
# so the result is not a permutation and the run keeps argument order. (That
# label's own command fails in the output labeller regardless.)
CI='' RUN_PARALLEL_HISTORY="$HIST" RUN_PARALLEL_JOBS=1 rp "x:echo ran-x" $'odd\nlabel:echo ran-odd' "y:echo ran-y"
want_no 'a broken reorder falls back to argument order' 'at once, slowest first'
want_order 'a broken reorder keeps argument order' '^\[x\] ran-x$' '^\[y\] ran-y$'

# CI has no history: nothing is read and nothing is written.
rm -f "$HIST"
CI=true RUN_PARALLEL_HISTORY="$HIST" RUN_PARALLEL_JOBS=1 rp "a:echo ran"
if [[ -e "$HIST" ]]; then
	printf 'FAIL %-42s %s was written\n' 'CI writes no history' "$HIST" >&2
	fails=$((fails + 1))
else
	printf 'ok   %-42s\n' 'CI writes no history'
fi

if (( fails > 0 )); then
	echo "run-parallel-test: $fails failure(s)" >&2
	exit 1
fi
echo "run-parallel-test: all assertions passed"
