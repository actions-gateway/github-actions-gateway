#!/usr/bin/env bash
#
# local-throttle.sh — emit resource-throttle settings for heavy local builds, so
# a `make check` on an interactive GUI dev machine does not starve the desktop.
#
# Usage (consumed by the root Makefile and scripts/lib/common.sh):
#   scripts/agent/local-throttle.sh jobs         # heavy-phase parallelism cap
#   scripts/agent/local-throttle.sh fanout-jobs  # run-parallel fan-out cap
#   scripts/agent/local-throttle.sh prefix       # command priority wrapper
#   scripts/agent/local-throttle.sh lockfile [N] # Nth cross-session lock path (default 1)
#   scripts/agent/local-throttle.sh slots        # concurrent heavy runs allowed
#   scripts/agent/local-throttle.sh workers      # parallel-dispatch sessions to host
#
# `jobs`, `prefix`, `lockfile` and `slots` print nothing unless throttling is
# active: macOS, or Linux with DISPLAY or WAYLAND_DISPLAY set, and in both
# cases CI unset and GAG_LOCAL_THROTTLE not `off`. `fanout-jobs` also answers
# on CI, and `workers` answers everywhere. An unknown verb exits 2 while
# throttling is active; otherwise it prints nothing and exits 0.
#
# Environment:
#   GAG_LOCAL_THROTTLE=off   local opt-out
#   CI                       any value turns the desktop throttle off
#   GAG_HEAVY_BUILD_SLOTS=N  overrides `slots` (1 is strict serialization)
#   GAG_DISPATCH_WORKERS=N   overrides `workers`
#
# Why each setting is what it is, with the measurements:
# docs/development/testing.md § Resource auto-throttle on GUI dev machines and
# § The fast gates fan out past the heavy-build semaphore; `workers` is in
# docs/development/parallel-dispatch.md § Concurrency and contention.
set -euo pipefail
shopt -s inherit_errexit

# Physical cores left for the GUI/foreground apps when throttling.
readonly GUI_CORE_HEADROOM=2

# How far a CI fan-out may oversubscribe the runner's vCPUs. Not an optimum:
# the evidence is in testing.md § The fast gates fan out past the heavy-build
# semaphore, so re-measure before changing it.
readonly CI_OVERSUBSCRIPTION=4

# Concurrent heavy runs allowed on a machine with enough cores to overlap two of
# them. Below that there is nothing to overlap: 3 physical cores means jobs=1,
# and a second holder would just thrash the one core the UI is not using.
readonly DEFAULT_HEAVY_BUILD_SLOTS=2
readonly MIN_CORES_FOR_MULTIPLE_SLOTS=4

# Parallel-dispatch worker sizing, in MB. WORKER_SESSION is one Claude Code
# session's resident set (measured 0.60 GB peak, rounded up); HEAVY_GATE_PEAK is
# one `make check` holder's peak across the go toolchain and linters (measured
# 4.08 GB during cover-check on a fully cold build cache), charged once per slot
# rather than per worker; DESKTOP_RESERVE is the OS plus the apps a developer
# keeps open beside the batch.
readonly WORKER_SESSION_MB=768
readonly HEAVY_GATE_PEAK_MB=4096
readonly DESKTOP_RESERVE_MB=16384
readonly MAX_DISPATCH_WORKERS=12

# os_kind prints a normalized platform tag: darwin | linux | other.
os_kind() {
	case "$(uname -s)" in
		Darwin) printf 'darwin' ;;
		Linux) printf 'linux' ;;
		*) printf 'other' ;;
	esac
}

# linux_has_gui returns success when a graphical session is present, i.e. there
# is a desktop to keep responsive. False on headless servers, plain SSH, and CI.
linux_has_gui() {
	[[ -n "${DISPLAY:-}" || -n "${WAYLAND_DISPLAY:-}" ]]
}

# throttle_active returns success only on an interactive, GUI-bearing dev shell
# that is not CI and has not opted out.
throttle_active() {
	[[ "${GAG_LOCAL_THROTTLE:-}" == off ]] && return 1
	[[ -n "${CI:-}" ]] && return 1
	case "$(os_kind)" in
		darwin) return 0 ;;
		linux) linux_has_gui ;;
		*) return 1 ;;
	esac
}

# warn_ci_on_darwin names on stderr what a set CI turns off on a Mac. Every
# runner this repo uses is Linux, so the combination is almost always a local
# `CI=true make check`, which would otherwise drop the desktop's protection
# without a word. It warns rather than refuses: a genuine macOS runner
# loses one stderr line and nothing else.
warn_ci_on_darwin() {
	[[ -n "${CI:-}" && "${GAG_LOCAL_THROTTLE:-}" != off ]] || return 0
	[[ "$(os_kind)" == darwin ]] || return 0
	printf '%s\n' 'local-throttle: CI is set on a Mac, so heavy phases run with no nice/taskpolicy prefix, no core cap and no heavy-build slot. Unset CI to keep the desktop protected; GAG_LOCAL_THROTTLE=off is the local opt-out.' >&2
}

# physical_cores prints a best-effort physical (not logical) core count,
# defaulting to 1 when it cannot be determined.
physical_cores() {
	local n=""
	case "$(os_kind)" in
		darwin)
			n="$(sysctl -n hw.physicalcpu 2>/dev/null || true)"
			;;
		linux)
			# Count distinct (socket, core) pairs so hyperthreads count once.
			if command -v lscpu >/dev/null 2>&1; then
				n="$(lscpu -p=socket,core 2>/dev/null | grep -v '^#' | sort -u | wc -l | tr -d '[:space:]' || true)"
			fi
			# Fall back to logical CPUs when lscpu is unavailable or returned 0.
			if [[ -z "$n" || "$n" == "0" ]] && command -v nproc >/dev/null 2>&1; then
				n="$(nproc 2>/dev/null || true)"
			fi
			;;
	esac
	[[ "$n" =~ ^[0-9]+$ ]] || n=1
	(( n < 1 )) && n=1
	printf '%s' "$n"
}

# logical_cpus prints the CPU count the OS advertises, or 0 when it cannot be
# read. Distinct from physical_cores on purpose: that one counts a hyperthread
# pair once, because two threads on one core cannot both keep a desktop
# responsive. A CI runner has no desktop and is provisioned and billed in
# vCPUs, so vCPUs are the unit its fan-out cap belongs to.
#
# 0 rather than physical_cores' 1 on failure: the caller treats 0 as "no cap".
# Falling back to 1 would serialize a 130-suite fan-out on a machine we merely
# failed to measure.
logical_cpus() {
	local n=""
	case "$(os_kind)" in
		darwin) n="$(sysctl -n hw.logicalcpu 2>/dev/null || true)" ;;
		linux)
			if command -v nproc >/dev/null 2>&1; then
				n="$(nproc 2>/dev/null || true)"
			fi
			;;
	esac
	[[ "$n" =~ ^[0-9]+$ ]] || n=0
	printf '%s' "$n"
}

# compute_jobs prints max(1, physical_cores - GUI_CORE_HEADROOM).
compute_jobs() {
	local cores jobs
	cores="$(physical_cores)"
	jobs=$(( cores - GUI_CORE_HEADROOM ))
	(( jobs < 1 )) && jobs=1
	printf '%s\n' "$jobs"
}

# compute_ci_jobs prints the fan-out cap for a CI runner: its vCPU count times
# CI_OVERSUBSCRIPTION, or 0 when the vCPU count cannot be read, which leaves the
# run uncapped. The count is the host's, so it is wrong on a lane with a cgroup
# CPU quota (`limits.cpu`); no lane this repo runs sets one.
compute_ci_jobs() {
	local cpus
	cpus="$(logical_cpus)"
	(( cpus < 1 )) && { printf '0\n'; return; }
	printf '%s\n' $(( cpus * CI_OVERSUBSCRIPTION ))
}

# compute_fanout_jobs prints the cap for a run-parallel.sh fan-out: `jobs` on a
# GUI dev shell, compute_ci_jobs on CI. Keep it a separate verb: init_throttle
# feeds `jobs` to GOMAXPROCS, `golangci-lint -j` and `go test -p`, so a CI
# answer from `jobs` would oversubscribe every Go job to bound a shell fan-out.
compute_fanout_jobs() {
	if [[ -n "${CI:-}" ]]; then
		compute_ci_jobs
		return
	fi
	throttle_active || return 0
	compute_jobs
}

# has_ionice returns success when ionice(1) is installed. A named function rather
# than an inline `command -v` so local-throttle-test.sh can assert BOTH Linux
# branches on a machine that has neither tool.
has_ionice() {
	command -v ionice >/dev/null 2>&1
}

# qos_prefix prints the per-OS command wrapper that drops the build to
# background/idle scheduling priority.
qos_prefix() {
	local prefix
	case "$(os_kind)" in
		darwin)
			# `-d throttle` demotes disk I/O only (taskpolicy is the only macOS
			# knob that throttles I/O — there is no ionice); `nice -n 10` adds the
			# CPU demotion. Deliberately NOT a `-c` QoS clamp: that confines the
			# build to one performance cluster (testing.md § Resource auto-throttle).
			printf '%s\n' "nice -n 10 taskpolicy -d throttle"
			;;
		linux)
			prefix="nice -n 19"
			# ionice (util-linux) is usually present but not guaranteed; idle I/O
			# class further protects the desktop from build I/O storms.
			if has_ionice; then
				prefix="${prefix} ionice -c 3"
			fi
			printf '%s\n' "$prefix"
			;;
	esac
}

# compute_slots prints how many heavy runs may proceed concurrently.
# GAG_HEAVY_BUILD_SLOTS overrides it (1 restores the old strict serialization);
# a non-numeric or zero override is ignored rather than breaking a build.
compute_slots() {
	local override="${GAG_HEAVY_BUILD_SLOTS:-}"
	if [[ "$override" =~ ^[0-9]+$ ]] && (( override >= 1 )); then
		printf '%s\n' "$override"
		return
	fi
	if (( $(physical_cores) >= MIN_CORES_FOR_MULTIPLE_SLOTS )); then
		printf '%s\n' "$DEFAULT_HEAVY_BUILD_SLOTS"
	else
		printf '1\n'
	fi
}

# total_ram_mb prints physical RAM in MB, or 0 when it cannot be determined —
# which sizes workers down to 1 rather than inventing capacity.
total_ram_mb() {
	local bytes kb
	case "$(os_kind)" in
		darwin)
			bytes="$(sysctl -n hw.memsize 2>/dev/null || true)"
			if [[ "$bytes" =~ ^[0-9]+$ ]]; then
				printf '%s' $(( bytes / 1048576 ))
				return
			fi
			;;
		linux)
			kb="$(awk '/^MemTotal:/ { print $2; exit }' /proc/meminfo 2>/dev/null || true)"
			if [[ "$kb" =~ ^[0-9]+$ ]]; then
				printf '%s' $(( kb / 1024 ))
				return
			fi
			;;
	esac
	printf '0'
}

# compute_workers prints how many parallel-dispatch worker sessions this machine
# should host: the smaller of what RAM and cores allow, under a flat ceiling.
# GAG_DISPATCH_WORKERS overrides it; a non-numeric or zero override is ignored.
compute_workers() {
	local override="${GAG_DISPATCH_WORKERS:-}"
	if [[ "$override" =~ ^[0-9]+$ ]] && (( override >= 1 )); then
		printf '%s\n' "$override"
		return
	fi

	local budget n cores
	budget=$(( $(total_ram_mb) - DESKTOP_RESERVE_MB - $(compute_slots) * HEAVY_GATE_PEAK_MB ))
	n=$(( budget / WORKER_SESSION_MB ))

	cores="$(physical_cores)"
	(( n > cores )) && n=$cores
	(( n > MAX_DISPATCH_WORKERS )) && n=$MAX_DISPATCH_WORKERS
	(( n < 1 )) && n=1
	printf '%s\n' "$n"
}

# lock_file [N] prints the path of the Nth advisory lock (default 1) bounding the
# heavy build phases across sessions on one machine. The files live in the
# per-user cache dir, outside any worktree, so every checkout shares them.
# Slot 1 has no index in its filename because a checkout on the single-lock
# code takes exactly that path and must contend with slot 1.
lock_file() {
	local index="${1:-1}"
	[[ "$index" =~ ^[0-9]+$ ]] && (( index >= 1 )) || index=1
	local base
	case "$(os_kind)" in
		darwin) base="$HOME/Library/Caches" ;;
		linux) base="${XDG_CACHE_HOME:-$HOME/.cache}" ;;
		*) return 0 ;;
	esac
	local dir="$base/github-actions-gateway"
	# A missing cache dir or unwritable home should never break a build — fall
	# back to no lock (unserialized) rather than failing.
	mkdir -p "$dir" 2>/dev/null || return 0
	if (( index == 1 )); then
		printf '%s\n' "$dir/local-heavy-build.lock"
	else
		printf '%s\n' "$dir/local-heavy-build.$index.lock"
	fi
}

main() {
	local want="${1:-}"

	# `workers` is sizing advice for a dispatcher, not a throttle applied to a
	# build, so it answers on headless shells too — where an empty string would
	# leave the dispatcher with no number at all.
	if [[ "$want" == "workers" ]]; then
		compute_workers
		return
	fi

	# `fanout-jobs` answers on CI, which `jobs` deliberately does not; see
	# compute_fanout_jobs for why they are different numbers.
	if [[ "$want" == "fanout-jobs" ]]; then
		compute_fanout_jobs
		return
	fi

	# Every heavy phase asks for `prefix` once, which makes it the one verb
	# that reaches a person running the gate.
	[[ "$want" == prefix ]] && warn_ci_on_darwin

	# Off-switch and non-GUI/CI: print nothing so the Makefile runs unthrottled.
	if ! throttle_active; then
		return 0
	fi

	case "$want" in
		jobs) compute_jobs ;;
		prefix) qos_prefix ;;
		lockfile) lock_file "${2:-1}" ;;
		slots) compute_slots ;;
		*)
			printf 'usage: %s {jobs|fanout-jobs|prefix|lockfile [N]|slots|workers}\n' "$0" >&2
			return 2
			;;
	esac
}

# Run main only when executed directly, so local-throttle-test.sh can source
# this file to exercise the pure sizing helpers without shelling out per case.
if [[ "${BASH_SOURCE[0]}" == "${0}" ]]; then
	main "$@"
fi
