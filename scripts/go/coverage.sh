#!/usr/bin/env bash
#
# Measure per-module unit-test coverage and gate it against a recorded baseline.
# One workspace-wide `go test -coverprofile` is split back per module, with
# generated and test-helper code filtered out (see EXCLUDE_RE), and `check` is a
# no-regression ratchet against coverage-baseline.txt, not a percentage target:
# docs/development/testing.md § Coverage measurement and the ratchet.
#
# Modes:
#   report   Run coverage and print the per-module table. Writes nothing.
#   update   Run coverage and (re)write coverage-baseline.txt. Use to record a
#            new floor after intentionally adding tests (coverage went UP) — or
#            to rebase the floor down with an explicit, reviewable diff.
#   check    Run coverage and fail if any module is below its baseline floor
#            minus TOLERANCE. This is the gate CI and `make cover-check` run.
#
# The -timeout below is 5m, a hang canary. `go test -timeout` is per-test-binary
# WALL clock, so a binary that is not scheduled spends the budget doing nothing.
# Why 5m and neither 2m nor 10m: docs/development/testing.md § The coverage
# budget is wall clock, so it measures scheduling.
#
# Applies scripts/agent/local-throttle.sh, so a manual run on a GUI dev machine
# stays desktop-safe; on CI/headless the prefix is empty.
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
cd "$REPO_ROOT"
# shellcheck source=scripts/lib/common.sh
source "$REPO_ROOT/scripts/lib/common.sh"

BASELINE_FILE="${BASELINE_FILE:-coverage-baseline.txt}"

# How far a module may drop below its recorded floor without failing the gate:
# the LARGER of TOLERANCE percentage points and TOLERANCE_STMT statements, sized
# per module by effective_tolerance below. Two units because a statement is
# worth 100/N pp: pp alone fails a small module on one flipped block, and
# statements alone would tighten the largest to a fraction of a point
# (docs/development/testing.md § Coverage measurement and the ratchet).
# TOLERANCE_STMT sits above the observed noise and under any real regression.
TOLERANCE="${COVERAGE_TOLERANCE:-0.5}"
TOLERANCE_STMT="${COVERAGE_TOLERANCE_STMT:-3}"

# Files excluded from the coverage profile before the percentage is computed, so
# the floor reflects production logic rather than code that churns the number
# without any test change:
#   zz_generated.*       controller-gen DeepCopy methods
#   groupversion_info.go kubebuilder scheme-registration boilerplate
#   /<pkg>test/, /<pkg>stub/, /test/   test-only helper packages
# main.go is deliberately NOT excluded: cmd/worker and cmd/proxy keep unit-tested
# logic in `package main`. docs/development/testing.md § Coverage measurement
# and the ratchet.
EXCLUDE_RE='(zz_generated.*\.go|groupversion_info\.go|/[a-z]+test/|/[a-z]+stub/|/test/)'

# effective_tolerance NSTMT — echo how many percentage points a module of NSTMT
# statements may drop below its floor: the larger of TOLERANCE and what
# TOLERANCE_STMT statements are worth on that denominator. NSTMT of 0 or "n/a"
# yields TOLERANCE, which defends nothing anyway on a module with no statements.
effective_tolerance() {
	awk -v t="$TOLERANCE" -v s="$TOLERANCE_STMT" -v n="$1" 'BEGIN {
		per_stmt = (n + 0 > 0) ? s * 100 / (n + 0) : 0
		printf "%.4f\n", (per_stmt > t + 0) ? per_stmt : t + 0
	}'
}

# coverage_toolchain [GOWORK_FILE] — echo the GOTOOLCHAIN the run uses: the
# caller's, when set, else the go directive of GOWORK_FILE (default go.work).
#
# The statement count is a property of the toolchain as well as the tree: go1.27
# splits coverage blocks differently, and on unchanged source counted cmd/proxy
# at 542 statements and 75.5% against go1.26.6's 386 and 80.8% (measured
# 2026-09-30). Every floor was recorded under the go.work version CI installs,
# so a newer host Go reads a regression nobody made. A `toolchain` line cannot
# fix this, since GOTOOLCHAIN=auto only ever switches up.
coverage_toolchain() {
	if [[ -n "${GOTOOLCHAIN:-}" ]]; then
		echo "$GOTOOLCHAIN"
		return
	fi
	awk '$1 == "go" && $2 ~ /^[0-9]+(\.[0-9]+)+$/ { print "go" $2; exit }' "${1:-$REPO_ROOT/go.work}"
}

# module_import_path DIR — echo the module path declared by DIR/go.mod. The
# coverage profile identifies packages by import path, so this is what maps a
# profiled line back to the go.work disk path the baseline is keyed by.
module_import_path() {
	awk '$1 == "module" { print $2; exit }' "$1/go.mod"
}

# module_profile MODPATH PROFILE — write the slice of merged profile PROFILE
# owned by module import path MODPATH: the `mode:` header, then every profiled
# line whose package path is under MODPATH/, minus files matching EXCLUDE_RE.
#
# The trailing `/` is the boundary that keeps one module path from swallowing
# another that merely shares its prefix (`.../agc` must not claim `.../agcutil`).
# Output is a valid profile `go tool cover -func` can total on its own; a
# header-only result means the module has no measurable coverage.
module_profile() {
	local modpath="$1" profile="$2"
	head -n1 "$profile"
	grep -E "^${modpath}/" "$profile" | grep -vE "$EXCLUDE_RE" || true
}

# profile_statements FILTERED -- echo the statement denominator for an
# already-filtered profile: the NumStmt column summed once per DISTINCT block,
# never once per line. A merged profile carries one row per (block, reporting
# test binary), so a raw line sum tracks the test cache instead of the tree:
# docs/development/testing.md § The denominator is counted per block, not per
# profile row.
# Only the denominator folds. Duplicate rows always agree on NumStmt but not
# always on the hit count, so dropping the rows themselves would drop a hit and
# move the percentage.
profile_statements() {
	awk 'NR > 1 && !seen[$1]++ { n += $(NF - 1) } END { print n + 0 }' "$1"
}

# uncached_packages — the go.work package dirs whose test result `go test` cannot
# key, as `./<dir>` patterns. The list is read from the out-of-module read gate's
# own UNCACHED map rather than copied here, so the two cannot drift: that gate is
# what fails when an undeclared package appears, and a second spelling of the
# list would go stale with nothing reporting it.
uncached_packages() {
	local pkg listing
	listing="$(scripts/go/check-test-cache-inputs.sh --uncached-packages)"
	while IFS= read -r pkg; do
		[[ -n "$pkg" ]] || continue
		printf './%s\n' "$pkg"
	done <<<"$listing"
}

# run_uncached_pass [GO FLAGS...] — force a fresh run of the packages `go test`
# cannot key a result for, the way scripts/go/go-test.sh does for `make test`
# (docs/development/testing.md § A root derived at runtime carries no `..` to
# sweep for). `make check` runs cover-check rather than go-test.sh, so this is
# the local gate that needs it.
#
# Uninstrumented: it must not clobber the merged profile run_coverage is
# building, and the package's coverage number already comes from there. The pass
# surfaces a failure rather than moving a number.
run_uncached_pass() {
	local pkg
	local pkgs=()
	while IFS= read -r pkg; do
		pkgs+=("$pkg")
	done < <(uncached_packages)
	((${#pkgs[@]} > 0)) || return 0

	echo "==> go test -count=1 ${pkgs[*]}" >&2
	# shellcheck disable=SC2086  # flag strings and the throttle prefix word-split intentionally
	$THROTTLE_PREFIX go test -trimpath -timeout 5m "$@" -count=1 "${pkgs[@]}" >&2
}

# run_coverage PROFILE — run the unit tests across every go.work module in one
# invocation, writing the merged coverage profile to PROFILE.
run_coverage() {
	local profile="$1" dir
	local patterns=() modules=()
	capture_modules modules workspace_modules
	for dir in "${modules[@]}"; do
		patterns+=("$dir/...")
	done

	init_throttle # sets THROTTLE_JOBS + THROTTLE_PREFIX
	local p_flag=""
	[[ -n "$THROTTLE_JOBS" ]] && p_flag="-p $THROTTLE_JOBS"
	# V / VERBOSE streams `go test -v` (matches make test) for debugging a hang.
	local verbose_flag=""
	[[ -n "${V:-}${VERBOSE:-}" ]] && verbose_flag="-v"
	[[ -n "$THROTTLE_JOBS" ]] && export GOMAXPROCS="$THROTTLE_JOBS"

	# go test's per-package output goes to stderr so a green run still shows the
	# `ok pkg` lines while this script's STDOUT stays the DIR<TAB>PCT table its
	# callers parse. GOMAXPROCS + -p match make test's throttle, and -trimpath
	# keeps the test-result cache key path-independent (scripts/go/go-test.sh).
	# The profile's line count tracks the cache rather than the tree, so nothing
	# downstream may sum those lines; see profile_statements.
	echo "==> go test -coverprofile ${patterns[*]}" >&2
	# shellcheck disable=SC2086  # flag strings and the throttle prefix word-split intentionally
	$THROTTLE_PREFIX go test -trimpath -timeout 5m $p_flag $verbose_flag \
		-coverprofile="$profile" "${patterns[@]}" >&2 || {
		echo "coverage: 'go test' failed (output above)" >&2
		exit 1
	}

	# shellcheck disable=SC2086  # flag strings word-split intentionally
	run_uncached_pass $p_flag $verbose_flag || {
		echo "coverage: forced uncached 'go test' pass failed (output above)" >&2
		exit 1
	}

	# Modules outside go.work cannot join the invocation above — they are a
	# separate build list, hence GOWORK=off and a run of their own — but they are
	# measured and ratcheted like any other. Each keeps its own profile rather
	# than merging into the one above, because totalling a profile compiles the
	# packages it names: `go tool cover -func` over a devtools line from the repo
	# root fails to resolve the import at all (the root is a workspace with a
	# vendor tree), so the total has to be taken from inside the module, with
	# GOWORK=off, which is what measure_all does.
	capture_modules modules firstparty_nonworkspace_modules
	for dir in "${modules[@]}"; do
		local nwprofile="$RUN_TMP/nonworkspace-${dir//\//_}.out"
		echo "==> go test -coverprofile ./$dir/... (GOWORK=off)" >&2
		(
			cd "$dir"
			export GOWORK=off
			# shellcheck disable=SC2086  # flag strings and the throttle prefix word-split intentionally
			$THROTTLE_PREFIX go test -trimpath -timeout 5m $p_flag $verbose_flag \
				-coverprofile="$nwprofile" ./... >&2
		) || {
			echo "coverage: 'go test' failed in $dir (output above)" >&2
			exit 1
		}
	done
	return 0
}

# measure_all — echo "DIR<TAB>PCT<TAB>NSTMT" per measured module: the go.work
# modules in go.work order, then the first-party modules outside it. PCT is "n/a" when the module has no statements covered by any test (e.g.
# a module with no _test.go files, or one whose every profiled file is excluded),
# and NSTMT is then 0. NSTMT is the module's statement denominator, which is what
# sizes the gate's tolerance (see effective_tolerance); the baseline file records
# only the first two fields.
measure_all() {
	local profile="$RUN_TMP/merged.out"
	run_coverage "$profile"

	local dir modpath filtered modules=()
	capture_modules modules workspace_modules
	for dir in "${modules[@]}"; do
		if [[ ! -s "$profile" ]]; then
			printf '%s\t%s\t%s\n' "$dir" "n/a" 0
			continue
		fi
		modpath="$(module_import_path "$dir")"
		filtered="$RUN_TMP/$(tr '/.' '__' <<<"$dir").filtered"
		module_profile "$modpath" "$profile" >"$filtered"
		report_module "$dir" "$filtered" ""
	done

	# Same reporting, one directory in, because the total compiles the packages.
	capture_modules modules firstparty_nonworkspace_modules
	for dir in "${modules[@]}"; do
		modpath="$(module_import_path "$dir")"
		filtered="$RUN_TMP/$(tr '/.' '__' <<<"$dir").filtered"
		module_profile "$modpath" "$RUN_TMP/nonworkspace-${dir//\//_}.out" >"$filtered"
		# Reported as ./DIR to match workspace_modules, which is the form the
		# baseline is keyed by; the bare DIR is the directory to total from.
		report_module "./$dir" "$filtered" "$dir"
	done
}

# report_module DIR FILTERED [TOTAL_IN] — echo DIR<TAB>PCT<TAB>NSTMT for one
# already-filtered profile. TOTAL_IN is the directory to total from, empty for a
# workspace module; a non-workspace module is totalled inside itself with
# GOWORK=off, since `go tool cover -func` resolves the imports it reads.
report_module() {
	local dir="$1" filtered="$2" total_in="$3" pct nstmt
	if [[ ! -s "$filtered" ]] || [[ "$(wc -l <"$filtered")" -le 1 ]]; then
		# Header only, or no profile at all — the module has no profiled lines, or
		# every covered statement was in an excluded file.
		printf '%s\t%s\t%s\n' "$dir" "n/a" 0
		return 0
	fi
	if [[ -n "$total_in" ]]; then
		pct="$(cd "$total_in" && GOWORK=off go tool cover -func="$REPO_ROOT/${filtered#"$REPO_ROOT/"}" |
			tail -n1 | awk '{print $NF}' | tr -d '%')"
	else
		pct="$(go tool cover -func="$filtered" | tail -n1 | awk '{print $NF}' | tr -d '%')"
	fi
	nstmt="$(profile_statements "$filtered")"
	printf '%s\t%s\t%s\n' "$dir" "$pct" "$nstmt"
}

cmd_report() {
	echo "Per-module unit-test coverage (generated/wiring code excluded):"
	measure_all | while IFS=$'\t' read -r dir pct nstmt; do
		printf '  %-20s %-7s (%s statements)\n' \
			"$dir" "${pct}$([[ "$pct" != "n/a" ]] && echo '%')" "$nstmt"
	done
}

cmd_update() {
	local tmp
	tmp="$(mktemp "$RUN_TMP/cover-baseline.XXXXXX")"
	{
		echo "# Per-module unit-test coverage baseline (no-regression ratchet floor)."
		echo "# Regenerate with: make cover-update   (or scripts/go/coverage.sh update)"
		echo "# Format: <module-disk-path><TAB><percent>   (n/a = no measurable coverage)"
		echo "# The gate (make cover-check) fails if a module drops more than the"
		echo "# larger of ${TOLERANCE}pp and ${TOLERANCE_STMT} statements below its floor."
		# Drop measure_all's statement-count column: the gate re-measures it, and
		# recording it here would make every refactor of a module's shape a
		# baseline diff even when its coverage did not move.
		measure_all | cut -f1,2
	} >"$tmp"
	mv "$tmp" "$BASELINE_FILE"
	echo "wrote $BASELINE_FILE"
	grep -v '^#' "$BASELINE_FILE" | while IFS=$'\t' read -r dir pct; do
		printf '  %-20s %s\n' "$dir" "${pct}$([[ "$pct" != "n/a" ]] && echo '%')"
	done
}

cmd_check() {
	if [[ ! -f "$BASELINE_FILE" ]]; then
		echo "coverage: no baseline at $BASELINE_FILE — run 'make cover-update' first" >&2
		exit 1
	fi

	local current failed=0
	current="$(measure_all)"

	# Compare each baseline floor against the current measurement.
	local dir floor now nstmt tol
	while IFS=$'\t' read -r dir floor; do
		[[ "$dir" =~ ^#.*$ || -z "$dir" ]] && continue
		now="$(awk -F'\t' -v d="$dir" '$1==d{print $2}' <<<"$current")"
		nstmt="$(awk -F'\t' -v d="$dir" '$1==d{print $3}' <<<"$current")"
		if [[ -z "$now" ]]; then
			echo "coverage: FAIL $dir — in baseline but not measured (module removed from go.work?)" >&2
			failed=1
			continue
		fi
		# A floor of "n/a" or a numerically-zero floor defends nothing: you
		# can't regress below "no coverage". Treating 0 like n/a also makes the
		# gate robust to a no-test module reporting an empty profile (n/a) vs a
		# 0.0% profile across Go versions — both mean the same here.
		if [[ "$floor" == "n/a" ]] || awk -v f="$floor" 'BEGIN{exit !(f+0==0)}'; then
			printf '  %-20s %s (no floor)\n' "$dir" "${now}$([[ "$now" != "n/a" ]] && echo '%')"
			continue
		fi
		if [[ "$now" == "n/a" ]]; then
			echo "coverage: FAIL $dir — had a ${floor}% floor but now measures no coverage" >&2
			failed=1
			continue
		fi
		# now >= floor - tol ? tol is sized against this module's own denominator,
		# and is printed either way so the output says what was actually allowed.
		tol="$(effective_tolerance "$nstmt")"
		if awk -v n="$now" -v f="$floor" -v t="$tol" 'BEGIN{exit !(n + t < f)}'; then
			printf '  %-20s %s%%  FAIL (floor %s%%, tolerance %spp over %s statements)\n' \
				"$dir" "$now" "$floor" "$tol" "$nstmt" >&2
			failed=1
		else
			printf '  %-20s %s%%  ok (floor %s%%, tolerance %spp)\n' "$dir" "$now" "$floor" "$tol"
			# Below the floor but inside tolerance. cmd/proxy once sat here for
			# 13 days: a change removed 8 statements, its number
			# moved 79.5 -> 79.3, and the gate printed a bare "ok" while the
			# shortfall ate the budget that transient noise needed. The tolerance
			# is for noise, so a floor the tree can no longer reach is a stale
			# record, not a pass.
			if awk -v n="$now" -v f="$floor" 'BEGIN{exit !(n + 0 < f + 0)}'; then
				# shellcheck disable=SC2016  # backticks are literal text in the message
				printf '  note: %s is BELOW its floor (%s%% < %s%%) and passing only on tolerance — re-record with `make cover-update`\n' \
					"$dir" "$now" "$floor"
			fi
		fi
	done <"$BASELINE_FILE"

	# Warn (do not fail) when a module's coverage has risen well above its floor:
	# a good moment to ratchet the baseline up with `make cover-update`.
	while IFS=$'\t' read -r dir now _; do
		floor="$(awk -F'\t' -v d="$dir" '!/^#/ && $1==d{print $2}' "$BASELINE_FILE")"
		[[ -z "$floor" || "$floor" == "n/a" || "$now" == "n/a" ]] && continue
		if awk -v n="$now" -v f="$floor" 'BEGIN{exit !(n > f + 2)}'; then
			# shellcheck disable=SC2016  # backticks are literal text in the message
			printf '  note: %s rose to %s%% (floor %s%%) — consider `make cover-update`\n' "$dir" "$now" "$floor"
		fi
	done <<<"$current"

	if [[ "$failed" -ne 0 ]]; then
		echo "coverage: regression below baseline floor — add tests or, if intentional, rebaseline with 'make cover-update'" >&2
		exit 1
	fi
	echo "coverage: all modules at or above their baseline floor"
}

main() {
	# Serialize against a concurrent heavy build (queue rather than saturate
	# cores) — the same desktop-safety make test has — so make check can fold in
	# the coverage ratchet without a second, unthrottled test pass. No-op on
	# CI/headless. Must run before anything else: it re-execs this script.
	serialize_heavy_build "$@"

	# Pin the toolchain the floors were recorded under (see coverage_toolchain).
	# A host without it downloads it once into the module cache; on CI it is
	# the toolchain setup-go already installed, so nothing changes there.
	GOTOOLCHAIN="$(coverage_toolchain)"
	export GOTOOLCHAIN
	echo "==> GOTOOLCHAIN=$GOTOOLCHAIN" >&2

	# Coverage temp files live in a per-run directory under the repo-local,
	# gitignored tmp/, never the host-wide $TMPDIR, which concurrent worktrees
	# and sessions share. The trap removes it on any exit, SIGTERM/SIGINT
	# included, so a killed run cannot strand a `cover.XXXXXX.out` that makes the
	# next `mktemp` fail and report spurious "no coverage" regressions.
	mkdir -p "$REPO_ROOT/tmp"
	# Best-effort sweep of any cover.* run directory left by a prior run that was
	# SIGKILLed or crashed before its trap could fire (SIGTERM is handled by the
	# trap below). Safe here: serialize_heavy_build has returned, so no concurrent
	# same-worktree coverage run is holding one, and each run's directory is
	# uniquely named so this can never touch a live sibling.
	rm -rf "$REPO_ROOT"/tmp/cover.* 2>/dev/null || true
	RUN_TMP="$(mktemp -d "$REPO_ROOT/tmp/cover.XXXXXX")"
	cleanup() { rm -rf "$RUN_TMP" 2>/dev/null || true; }
	trap cleanup EXIT
	trap 'cleanup; exit 130' INT
	trap 'cleanup; exit 143' TERM

	case "${1:-report}" in
		report) cmd_report ;;
		update) cmd_update ;;
		check)  cmd_check ;;
		*) echo "usage: $0 {report|update|check}" >&2; exit 2 ;;
	esac
}

# Run main only when executed directly, so coverage-test.sh can source this file
# and exercise the pure profile-splitting helpers without running the suite.
if [[ "${BASH_SOURCE[0]}" == "${0}" ]]; then
	main "$@"
fi
