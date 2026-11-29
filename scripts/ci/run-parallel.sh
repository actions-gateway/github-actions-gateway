#!/usr/bin/env bash
# run-parallel.sh — run commands in parallel with labeled, real-time output.
#
# Usage:
#   scripts/ci/run-parallel.sh "label1:cmd1 [args]" "label2:cmd2 [args]" ...
#
# Each argument is a "label:command" pair. Output lines are prefixed with
# [label] so concurrent output remains attributable.
#
# The summary separates two outcomes, because they call for different responses:
#
#   FAILED — the command ran to a verdict and the verdict was bad. Exit 1.
#   KILLED — a signal ended the command (128+n) before it reached a verdict.
#            Exit is that command's own status, so a caller can tell the two
#            apart without parsing the summary.
#
# A FAILED entry is a defect to go and read. A KILLED one usually is not: this
# runner never kills a child (every pid is waited, siblings are never
# cancelled), so 128+n means the signal came from elsewhere, and under host
# contention that is SIGTERM. Both are still reported and both still exit
# non-zero — a killed command did not do its work, and 137 is the OOM killer's.
#
# Every run ends with per-label wall time, slowest first. Uncapped, a
# fan-out's total is its slowest member. Capped, it can be the queue draining
# instead, and a member's wall time then includes the cores it shared, so the
# block ranks waiting as well as work.
#
# RUN_PARALLEL_JOBS — how many commands may run at once. Unset or 0 starts every
# command immediately, so a 130-suite fan-out is 130 concurrent processes by
# construction. The Makefile exports the throttle's `fanout-jobs` as the
# default: physical cores minus two on a GUI dev shell, and four
# times the vCPU count on CI, where the uncapped width was 32x a runner's
# cores. The width in force is announced before the first spawn. A cap inherits
# into a nested fan-out, so `make check` at N holds each level to N rather than
# the whole tree. Slots are handed out in
# argument order unless RUN_PARALLEL_HISTORY reorders them (below), and reaping is `wait -n -p` (bash 5.1+, the floor
# check-tools.sh declares), because the parent has to learn which child freed a
# slot, and a per-pid wait in spawn order cannot.
#
# RUN_PARALLEL_GIT_TRACE_DIR — when set to an absolute, existing directory, each
# child runs under GIT_TRACE=$dir/<label>.trace. `make scripts-test` sets it so
# check-fixture-maintenance.sh can hold every suite to the no-background-git
# invariant off the run that already happens. The variable reaches one
# level only; GIT_TRACE itself cascades, so every git a child runs at any depth
# lands in that child's one file.
#
# RUN_PARALLEL_HISTORY — a file of each label's last wall time. A capped run
# starts the slowest recorded labels first, and an unrecorded label ahead of
# them all, so a long command is not left to run alone at the end. Every run
# records its times. Unset means a per-user cache file shared by every
# worktree; `off`, or CI, means no history and argument order. The order
# changes when a command starts, never what it reports.
#
# Example:
#   scripts/ci/run-parallel.sh \
#     "cert-manager:make apply-cert-manager" \
#     "bake:docker buildx bake --file docker-bake.hcl"

set -euo pipefail
shopt -s inherit_errexit

if (( $# == 0 )); then
    printf 'usage: %s "label1:cmd1" "label2:cmd2" ...\n' "${0##*/}" >&2
    exit 1
fi

jobs="${RUN_PARALLEL_JOBS:-0}"
if [[ ! "$jobs" =~ ^[0-9]+$ ]]; then
    printf '%s: RUN_PARALLEL_JOBS must be a non-negative integer, got %q\n' "${0##*/}" "$jobs" >&2
    exit 1
fi

history_file() {
    [[ -z "${CI:-}" && "${RUN_PARALLEL_HISTORY:-}" != off ]] || return 0
    if [[ -n "${RUN_PARALLEL_HISTORY:-}" ]]; then
        printf '%s\n' "$RUN_PARALLEL_HISTORY"
        return 0
    fi
    case "$(uname -s)" in
        Darwin) printf '%s\n' "$HOME/Library/Caches/github-actions-gateway/run-parallel-history.tsv" ;;
        Linux) printf '%s\n' "${XDG_CACHE_HOME:-$HOME/.cache}/github-actions-gateway/run-parallel-history.tsv" ;;
    esac
}

# longest_first HISTORY LABEL... — print each LABEL's 0-based argument index,
# slowest recorded first, unrecorded ahead of all of them, ties in argument
# order. An unreadable HISTORY records nothing, which is argument order.
longest_first() {
    local history="$1"
    shift
    printf '%s\n' "$@" | awk -v h="$history" '
        BEGIN {
            while ((getline line < h) > 0) {
                split(line, f, "\t")
                if (f[2] ~ /^[0-9]+$/) secs[f[1]] = f[2]
            }
        }
        { printf "%d\t%d\n", ($0 in secs ? secs[$0] : 999999999), NR - 1 }
    ' | sort -t "$(printf '\t')" -k1,1nr -k2,2n | cut -f2
}

# record_history HISTORY — fold this run's times into HISTORY, newest winning,
# through a rename so a concurrent reader never sees a partial file.
record_history() {
    local history="$1" tmp
    mkdir -p "$(dirname "$history")" 2>/dev/null || return 0
    tmp="$history.$$"
    if cat "$timings"/* 2>/dev/null | awk -F'\t' -v h="$history" '
        $1 ~ /^[0-9]+$/ && !($2 in seen) { seen[$2] = 1; print $2 "\t" $1 }
        END {
            while ((getline line < h) > 0) {
                split(line, f, "\t")
                if (!(f[1] in seen)) { seen[f[1]] = 1; print line }
            }
        }
    ' >"$tmp"; then
        mv -f "$tmp" "$history"
    else
        rm -f "$tmp"
    fi
}

specs=("$@")
order=()
for (( i = 0; i < $#; i++ )); do
    order+=("$i")
done
history="$(history_file)"
ordering=''
if (( jobs > 0 )) && [[ -n "$history" && -s "$history" ]]; then
    spec_labels=()
    for spec in "${specs[@]}"; do
        spec_labels+=("${spec%%:*}")
    done
    ordered="$(longest_first "$history" "${spec_labels[@]}")"
    mapfile -t reordered <<<"$ordered"
    # Anything but a permutation of the indices would skip a command or run
    # one twice, so keep argument order unless every index appears once.
    declare -A placed=()
    for i in "${reordered[@]}"; do
        [[ "$i" =~ ^[0-9]+$ ]] && (( i < $# )) && placed[$i]=1
    done
    if (( ${#reordered[@]} == $# && ${#placed[@]} == $# )); then
        order=("${reordered[@]}")
        ordering=", slowest first from $history"
    fi
fi

# Announced before the first spawn rather than in the summary: a run its job
# timeout cancels mid-fan-out never reaches the summary, and the width it ran at
# is the first thing anyone reading that cancelled log needs.
if (( jobs > 0 )); then
    printf '[run-parallel] %d command(s), at most %d at once%s\n' "$#" "$jobs" "$ordering"
else
    printf '[run-parallel] %d command(s), unbounded\n' "$#"
fi

pids=()
labels=()
# Exit status by spawn index, recorded as children are reaped in finish order.
# Keyed by index rather than pid: under a cap a child reaped early can have its
# pid reused by a later spawn, and a pid-keyed table would then hold only the
# later child's status.
status=()
declare -A idx_of=()
running=0

# reap_one — wait for any one child and record its status against its index.
# `wait -n -p` unsets the variable when it reaps nothing, hence the default.
reap_one() {
    local pid rc=0
    wait -n -p pid || rc=$?
    if [[ -z "${pid:-}" || -z "${idx_of[$pid]:-}" ]]; then
        printf '%s: wait -n returned %d with no child of ours to reap\n' "${0##*/}" "$rc" >&2
        exit 1
    fi
    status[${idx_of[$pid]}]="$rc"
    unset "idx_of[$pid]"
    running=$(( running - 1 ))
}

# Children report their own wall time here: a subshell cannot assign to the
# parent, and the parent cannot time them itself because `wait` collects in spawn
# order while commands finish in any order.
timings="$(mktemp -d)"

# cleanup signals only children still running: in idx_of (not yet collected by
# reap_one) and in `jobs -rp`. bash reaps an exited child from its SIGCHLD
# handler before `wait` collects it, so idx_of alone can name a pid the kernel
# has already freed, and the host allocates pids fast enough to wrap within one
# fan-out, so signalling it sends SIGTERM to an unrelated process.
# `jobs -rp` read in the EXIT trap omits a child bash has reaped (measured on
# bash 5.3.15). A child that exits between that read and its kill can still be
# reaped in between; bash offers no way to close that window. It runs once, at
# EXIT: a signal exits through on_signal, so no child is signalled twice.
#
# shellcheck disable=SC2329 # invoked by `trap cleanup EXIT`; shellcheck 0.11 misses
# that whenever the script ends in an explicit `exit`.
cleanup() {
    local pid running_pids
    running_pids=" $(jobs -rp | tr '\n' ' ') "
    for pid in "${!idx_of[@]}"; do
        [[ "$running_pids" == *" $pid "* ]] || continue
        kill "$pid" 2>/dev/null || true
    done
    rm -rf "$timings"
}
# on_signal SIG — the runner itself was signalled, not a child: say so and exit
# 128+n, so a caller reads it as killed rather than failed.
#
# shellcheck disable=SC2329 # invoked by the INT and TERM traps below.
on_signal() {
    printf '%s: received signal %d (exit %d); the runner itself was signalled, not a child\n' \
        "${0##*/}" "$1" "$(( 128 + $1 ))" >&2
    exit "$(( 128 + $1 ))"
}
trap cleanup EXIT
trap 'on_signal 2' INT
trap 'on_signal 15' TERM

for i in "${order[@]}"; do
    spec="${specs[$i]}"
    label="${spec%%:*}"
    cmd="${spec#*:}"
    idx="${#pids[@]}"
    if (( jobs > 0 && running >= jobs )); then
        reap_one
    fi
    # Wrap in a subshell so $! is the subshell's PID and wait correctly reflects
    # the pipeline's exit code (via inherited pipefail) rather than awk's.
    # awk -v passes the label as a literal string, avoiding sed delimiter and
    # metacharacter issues. fflush() ensures lines appear in real time.
    #
    # The status is captured off the pipeline and the subshell exits on it, so
    # nothing between the two can change the verdict — the timing write is
    # advisory, and a full disk or an unwritable TMPDIR costs a duration rather
    # than a gate's red or green. `date +%s` rather than SECONDS: resetting
    # SECONDS per subshell reads to shellcheck as a lost assignment (SC2030), and
    # the suppression would be wider than the line it covers.
    (
        started="$(date +%s)"
        # Opt-in per-child git trace, so a fan-out can measure what git its
        # children spawned without running them a second time. One file
        # per label, because a shared one interleaves under concurrency. The
        # caller's dir must be absolute: git 2.55.0 answers a relative GIT_TRACE
        # with `unknown trace value` and traces to stderr, which this runner
        # labels and merges into the gate's own output.
        if [[ -n "${RUN_PARALLEL_GIT_TRACE_DIR:-}" ]]; then
            export GIT_TRACE="$RUN_PARALLEL_GIT_TRACE_DIR/$label.trace"
            # Not inherited past this child: a nested fan-out would re-point
            # GIT_TRACE at its own labels, so a suite's git would land under a
            # name that is not a suite and its own file would never be written.
            # GIT_TRACE itself still cascades, which is what keeps every git a
            # suite runs, at any depth, in that suite's one file.
            unset RUN_PARALLEL_GIT_TRACE_DIR
        fi
        rc=0
        bash -c "$cmd" 2>&1 | awk -v label="[$label]" '{ print label, $0; fflush() }' || rc=$?
        printf '%s\t%s\n' "$(( $(date +%s) - started ))" "$label" > "$timings/$idx" || true
        exit "$rc"
    ) &
    pids+=($!)
    labels+=("$label")
    idx_of[$!]="$idx"
    running=$(( running + 1 ))
done

while (( running > 0 )); do
    reap_one
done

failed=()
killed=()
kill_rc=0
for i in "${!pids[@]}"; do
    rc="${status[$i]}"
    (( rc == 0 )) && continue
    # A bare label cannot separate an assertion failing (small rc) from a
    # command the kernel killed (128+n; 137 is the OOM killer's) or one that was
    # never found (127), so the status goes in the summary.
    #
    # 128 itself is not a signal death — git spends it on any fatal error — so
    # the split is rc > 128, not rc >= 128.
    if (( rc > 128 )); then
        killed+=("${labels[$i]} (signal $(( rc - 128 )), exit $rc)")
        (( kill_rc == 0 )) && kill_rc=$rc
    else
        failed+=("${labels[$i]} (exit $rc)")
    fi
done

# Wall time before the failure summary, so a red run still ends on its failures.
# A command killed before it could report leaves no file and prints "?".
{
    for i in "${!labels[@]}"; do
        if [[ -s "$timings/$i" ]]; then
            cat "$timings/$i"
        else
            printf '%s\t%s\n' -1 "${labels[$i]}"
        fi
    done
} | sort -rn | awk -F'\t' '
    BEGIN { print "[run-parallel] wall time, slowest first:" }
    { printf "[run-parallel] %8s  %s\n", ($1 < 0 ? "?" : $1 "s"), $2 }
' || true
[[ -z "$history" ]] || record_history "$history" || true
printf '[run-parallel] elapsed %ss across %d command(s)\n' "$SECONDS" "${#labels[@]}"

if (( ${#failed[@]} > 0 )); then
    printf '[run-parallel] FAILED: %s\n' "${failed[@]}" >&2
fi
if (( ${#killed[@]} > 0 )); then
    printf '[run-parallel] KILLED: %s\n' "${killed[@]}" >&2
    printf '[run-parallel] KILLED means a signal ended the command before it reached a verdict. This runner never kills a child, so the signal came from elsewhere: SIGTERM (143) under host contention is not a gate failure, while signal 9 (137) is the OOM killer and is.\n' >&2
fi

# A verdict outranks a kill: exit 1 whenever anything reached a bad one.
# kill_rc stays 0 when nothing was killed, so a clean run exits 0 here.
(( ${#failed[@]} > 0 )) && exit 1
exit "$kill_rc"
