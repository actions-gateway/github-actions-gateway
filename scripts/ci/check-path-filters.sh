#!/usr/bin/env bash
#
# Reconcile the hand-maintained `dorny/paths-filter` lists in .github/workflows/
# against what the repo actually contains. A filter that omits a directory
# makes its gate go green by SKIPPING, which is what this guards. Ten
# assertions, argued in docs/development/testing.md § "The path-filter gate":
#
#   1. Registry completeness: every filter is listed below as workspace-covering
#      or narrow-by-design.
#   2. Module coverage: every workspace-covering filter matches every `go.work`
#      module.
#   3. Live paths: every pattern's literal prefix exists on disk.
#   4. Twice-written agreement: every TWICE_WRITTEN pair lists the same paths.
#   5. Twice-written completeness: a trigger path list beside another path list
#      is registered in TWICE_WRITTEN.
#   6. Globstar placement: every `filters:` pattern spells `**` where picomatch
#      still reads it as recursive.
#   7. Symlinked test inputs: a testdata/ symlink's target is matched by the
#      filter of each tier whose tests share its package.
#   8. Runs on main: every push leg to main is registered with what only it does.
#   9. Cache-key coverage: a leg that writes caches for other refs names every
#      file its cache keys hash.
#  10. Daily run: every merge-queue workflow runs in full on main each day, and
#      something reports it when that run fails.
#
# Backs `make path-filters-check` (part of `make check`) and the `path-filters`
# job in .github/workflows/unit-test.yml. Tests: check-path-filters-test.sh.
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
cd "$REPO_ROOT"
# shellcheck source=scripts/lib/common.sh
source "$REPO_ROOT/scripts/lib/common.sh"

WORKFLOW_DIR=".github/workflows"

# The glob metacharacters a picomatch pattern can carry, as a bracket expression
# (']' leads, where it is literal). Held in variables so the `=~` right-hand sides
# below stay unquoted — which is what makes bash treat them as regexes — without
# putting bare parentheses in the source, where they read as a subshell to any
# reader (and to shells with different quoting rules).
GLOB_METACHARS='[][*?!()]'
# The same set negated and anchored, capturing everything a pattern pins literally
# before its first metacharacter.
LITERAL_HEAD='^([^][*?!()]*)'

# Filters that must cover EVERY go.work module, as "<workflow>:<filter>". A
# filter belongs here when the jobs it gates compile, test, scan, or bake the
# whole workspace — ask what the gate actually does, not what its list happens to
# say today. Assertion 2 enforces the coverage; assertion 1 makes forgetting to
# classify a new filter a failure rather than a silent omission.
WORKSPACE_FILTERS=(
	'unit-test.yml:code'         # make lint + the -race unit suite + coverage, per module
	'integration-test.yml:code'  # the envtest suites, which import across modules
	'e2e-test.yml:e2e'           # bakes and deploys the images every module links into
	'security-scan.yml:code'     # go-vulncheck.sh loops workspace_modules; trivy scans the images
)

# Filters deliberately NARROWER than the workspace. Each is scoped to the inputs
# of one specific gate, so widening it to every module would just re-run that
# gate on changes that cannot affect it. Reasons are per-entry because the reason
# is the whole content of the decision.
NARROW_FILTERS=(
	'unit-test.yml:scripts'           # the scripts/ + hooks/ trees shellcheck and scripts-test gate
	'unit-test.yml:vendor'            # only what determines committed vendor/ contents
	'unit-test.yml:modules'           # the module files, the import graph, and the tidy scripts
	'unit-test.yml:workflows'         # the workflow filters this gate itself lints
	'security-scan.yml:chart'         # the Helm chart the Polaris posture scan renders
	'e2e-calico.yml:calico'           # NetworkPolicy/proxy code only; other PRs stay on the kindnet leg
	'e2e-test.yml:oomreporter'        # the oom-reporter's module, chart, image stage and lane script; it imports no other module
	'manifest-validate.yml:manifests' # generated YAML, not the Go types behind it
	'manifest-validate.yml:promql'    # the shipped PrometheusRule and the two docs describing its alerts
	'manifest-validate.yml:dashboards' # the two dashboards and the two screenshots the docs embed
	'manifest-validate.yml:dashboard_tables' # the four dashboards and the one doc whose tables describe them
	'manifest-validate.yml:webhook_selectors' # the webhook manifest and every file a rejection-counter selector can sit in
	'license-notices.yml:notices'     # vendor/ and the notices generator
	'doc-links.yml:docs'              # tracked Markdown plus the docs-content checkers and the site build
	'status-lint.yml:status'          # docs/queue/, docs/roadmap.md, and their linters
	'plan-hygiene.yml:plan'           # the whole docs/plan/ tree plus any .go file (for plan-ref scanning)
	'autoscaler-drift.yml:autoscaler' # the CA/kwok pins, the kwok manifests, and the matcher under test
	'autoscaler-drift.yml:karpenter'  # the Karpenter pins/recipe and its live test
	'autoscaler-drift.yml:drift_shared' # the anchor both arms splice in; no job reads its output
)

# Every path list the workflows write twice, as "<side>|<side>[|<scope>]", where
# a side is one of:
#   filter:<workflow>:<name>  a dorny/paths-filter filter
#   push:<workflow>           the workflow's on.push.paths
#   pr:<workflow>             the workflow's on.pull_request.paths
# A scope, when given, compares only the patterns under that prefix on both
# sides. Within one `filters:` block share with a YAML anchor instead; see
# docs/development/testing.md § "A path list written twice".
TWICE_WRITTEN=(
	# Two lanes over e2e-reusable.yml must run on the same scripts/ groups; the
	# rest of each filter is what makes the calico lane narrower.
	'filter:e2e-test.yml:e2e|filter:e2e-calico.yml:calico|scripts/'
	# Both legs scoped by their own trigger list.
	'pr:dockerfile-lint.yml|push:dockerfile-lint.yml'
	'pr:dogfood-images.yml|push:dogfood-images.yml'
)

# Workflows whose push to main writes the caches other refs restore, as
# "<workflow>[|<file holding the cache keys>]". The key file defaults to the
# workflow. Their on.push.paths is a list of cache inputs, not a second copy of
# the workflow's filter, so assertion 5 leaves it alone and assertion 9 holds it.
CACHE_WRITERS=(
	'unit-test.yml'
	'integration-test.yml'
	'e2e-test.yml|e2e-reusable.yml'
	'e2e-calico.yml'
	'manifest-validate.yml'
)

# The other workflows that may run on a push to main. The merge queue has already
# tested that commit, so each needs something only a push can do.
MAIN_PUSH=(
	'pages.yml'                   # publishes the dev docs, and re-checks the merged tree
	'release-freeze-watch.yml'    # asks whether main moved past the release candidate
	'dependabot-rebase-stale.yml' # main moving is what makes a Dependabot PR stale
	'dogfood-images.yml'          # publishes the dogfood runner images
	'dockerfile-lint.yml'         # has no merge_group leg, so nothing else lints the merged tree
)

# The workflow that reports a failed daily run, and the workflows that report
# their own instead.
DAILY_REPORTER='daily-run-report.yml'
DAILY_SELF_REPORTED=(
	'security-scan.yml' # its issue explains a new advisory, and a dispatch closes it
)

# The `filters:` value is a YAML string whose contents are themselves YAML, and
# `on.push.paths` is an ordinary list. Both are read by devtools/ci/pathfilters
# rather than by indentation. The awk this replaced matched `filters: |` and
# nothing else, so a valid reformat (`|-`, flow style, an anchor) made the gate
# report coverage errors naming patterns that were already present — and it
# silently dropped the flow-style `on.push.paths` that q468-retention-probe.yml
# and scaleset-probe.yml declare today. Rationale and the module layout:
# docs/development/go-workspaces.md.
PATHFILTERS_BIN=""

# ensure_pathfilters compiles the extractor, at most once per shell. The parsers
# below run dozens of times, and an exec of the built binary costs ~17ms against
# ~42ms for a `go run` that re-links on every call. Both main() and the parsers
# call this: check-path-filters-test.sh sources this file to drive the helpers
# against fixtures and never reaches main().
ensure_pathfilters() {
	[[ -n "$PATHFILTERS_BIN" ]] && return 0
	PATHFILTERS_BIN="$(devtool_bin "$REPO_ROOT/devtools" ci/pathfilters)"
}

# parse_filters WORKFLOW_PATH — one "<filter>\t<pattern>" row per pattern.
parse_filters() {
	ensure_pathfilters
	"$PATHFILTERS_BIN" filters "$1"
}

# parse_push_paths WORKFLOW_PATH — the `on.push.paths` entries, one per line.
# Empty when the workflow declares no push-paths list.
parse_push_paths() {
	ensure_pathfilters
	"$PATHFILTERS_BIN" push-paths "$1"
}

# parse_pr_paths WORKFLOW_PATH — the `on.pull_request.paths` entries, one per
# line. Empty when the workflow declares none.
parse_pr_paths() {
	ensure_pathfilters
	"$PATHFILTERS_BIN" pr-paths "$1"
}

# parse_push_branches WORKFLOW_PATH — the branch patterns a push must match to
# start the workflow, one per line. Empty when no branch push starts it.
parse_push_branches() {
	ensure_pathfilters
	"$PATHFILTERS_BIN" push-branches "$1"
}

# parse_events WORKFLOW_PATH KIND — the values of one kind of row that
# `pathfilters events` prints, one per line.
parse_events() {
	ensure_pathfilters
	"$PATHFILTERS_BIN" events "$1" | awk -F'\t' -v kind="$2" '$1 == kind { print $2 }'
}

# pattern_covers_dir PATTERN DIR — true when PATTERN matches every file under DIR.
# Only a recursive glob rooted at DIR or one of its ancestors does that: a bare
# `api` matches the literal path `api` and nothing beneath it (picomatch, which
# paths-filter uses, does not expand a directory to its tree), and `api/config/**`
# leaves the rest of the module ungated. A glob metacharacter inside the prefix
# makes the covered set unknowable by textual comparison, so it counts as no
# coverage — under-counting produces a fixable failure, over-counting reopens
# exactly the hole this gate closes.
pattern_covers_dir() {
	local pattern="$1" dir="$2" prefix
	[[ "$pattern" == '**' ]] && return 0
	[[ "$pattern" == *'/**' ]] || return 1
	prefix="${pattern%/**}"
	[[ "$prefix" =~ $GLOB_METACHARS ]] && return 1
	[[ "$dir" == "$prefix" || "$dir" == "$prefix"/* ]]
}

# literal_prefix PATTERN — print the longest leading path that PATTERN pins
# literally, or nothing when it pins none. A wholly literal pattern is its own
# prefix; otherwise only the whole segments before the first metacharacter count,
# so `scripts/!(dogfood)/**` yields `scripts` and `**/go.mod` yields nothing.
literal_prefix() {
	local pattern="$1" cut="$1"
	if [[ "$pattern" =~ $LITERAL_HEAD ]]; then
		cut="${BASH_REMATCH[1]}"
	fi
	if [[ "$cut" == "$pattern" ]]; then
		printf '%s' "$pattern"
		return 0
	fi
	[[ "$cut" == */* ]] || return 0
	printf '%s' "${cut%/*}"
}

# segment_globstar_degraded INDEX SEGMENT — true when SEGMENT carries a `**` that
# picomatch will not treat as recursive: one beside any other character, which
# collapses to a single `*`, except in a pattern-initial segment, where it
# still globstars (measured against dorny/paths-filter v4.0.2,
# @7b450fff21473bca461d4b92ce414b9d0420d706). The table, and why the leading
# exception is load-bearing: docs/development/testing.md § "Where a globstar
# works in a filter glob".
segment_globstar_degraded() {
	local index="$1" segment="$2"
	[[ "$segment" == *'**'* ]] || return 1
	[[ "$segment" == '**' ]] && return 1
	((index == 0)) && [[ "$segment" == '**'* ]] && return 1
	return 0
}

# broken_globstar PATTERN — true when any segment of PATTERN degrades.
broken_globstar() {
	local pattern="$1" segments i
	IFS='/' read -r -a segments <<<"$pattern"
	for i in "${!segments[@]}"; do
		segment_globstar_degraded "$i" "${segments[$i]}" && return 0
	done
	return 1
}

# globstar_fix PATTERN — PATTERN with each degraded `**` promoted to its own
# segment, e.g. `cmd/**.go` -> `cmd/**/*.go`. Offered as a suggestion, not a
# verdict: the rewrite is only obviously right for the `dir/**.ext` shape the
# hazard actually takes.
globstar_fix() {
	local pattern="$1" segments segment i fixed=()
	IFS='/' read -r -a segments <<<"$pattern"
	for i in "${!segments[@]}"; do
		segment="${segments[$i]}"
		if segment_globstar_degraded "$i" "$segment"; then
			segment="${segment/'**'/'**/*'}"
		fi
		fixed+=("$segment")
	done
	local IFS='/'
	printf '%s' "${fixed[*]}"
}

# contains ITEM ELEMENT... — true when ITEM equals one of the remaining args.
contains() {
	local item="$1" element
	shift
	for element in "$@"; do
		[[ "$element" == "$item" ]] && return 0
	done
	return 1
}

failures=0

fail() {
	echo "ERROR: $*" >&2
	failures=$((failures + 1))
}

# assert_registry_complete FOUND... — every filter present in the tree is
# classified, and every classified filter is still present.
assert_registry_complete() {
	local found=("$@") registered=("${WORKSPACE_FILTERS[@]}" "${NARROW_FILTERS[@]}") key
	for key in "${found[@]}"; do
		contains "$key" "${registered[@]}" && continue
		fail "$WORKFLOW_DIR/${key%%:*} declares filter '${key#*:}', which this gate does not know about.
  Decide what the jobs it gates actually exercise, then add '$key' to either
  WORKSPACE_FILTERS (it must cover every go.work module) or NARROW_FILTERS (it is
  scoped to one gate's inputs — say why) in scripts/ci/check-path-filters.sh."
	done
	for key in "${registered[@]}"; do
		contains "$key" "${found[@]}" && continue
		fail "scripts/ci/check-path-filters.sh registers '$key', but $WORKFLOW_DIR/${key%%:*} declares no such filter.
  Drop the stale entry, or fix the name if the filter was renamed."
	done
}

# assert_module_coverage MODULE... — every workspace-covering filter matches every
# module. Reported per (filter, module) so one run lists everything to add.
assert_module_coverage() {
	local modules=("$@") key workflow filter module pattern covered
	for key in "${WORKSPACE_FILTERS[@]}"; do
		workflow="${key%%:*}"
		filter="${key#*:}"
		for module in "${modules[@]}"; do
			covered=0
			while IFS=$'\t' read -r name pattern; do
				[[ "$name" == "$filter" ]] || continue
				if pattern_covers_dir "$pattern" "$module"; then
					covered=1
					break
				fi
			done < <(parse_filters "$WORKFLOW_DIR/$workflow")
			((covered)) && continue
			fail "$WORKFLOW_DIR/$workflow filter '$filter' does not cover go.work module '$module'.
  That gate compiles, scans, or bakes the whole workspace, so a change confined to
  '$module' would skip it and the gate would report green without testing anything
  (Q400). Add \"- '$module/**'\" to the '$filter' filter."
		done
	done
}

# assert_paths_live FOUND... — every pattern still pins a path that exists. A
# pattern left behind by a rename matches nothing and narrows its gate silently.
assert_paths_live() {
	local key workflow filter pattern prefix
	for key in "$@"; do
		workflow="${key%%:*}"
		filter="${key#*:}"
		while IFS=$'\t' read -r name pattern; do
			[[ "$name" == "$filter" ]] || continue
			prefix="$(literal_prefix "$pattern")"
			[[ -n "$prefix" ]] || continue
			[[ -e "$prefix" ]] && continue
			fail "$WORKFLOW_DIR/$workflow filter '$filter' lists '$pattern', but '$prefix' does not exist.
  The pattern matches nothing, so whatever it used to gate is now ungated. Point it
  at the current path, or remove it if the gate no longer needs it."
		done < <(parse_filters "$WORKFLOW_DIR/$workflow")
	done
}

# side_paths SIDE — print the paths SIDE lists, one per line, in document order.
# SIDE is a TWICE_WRITTEN side: filter:<workflow>:<name>, push:<workflow>, or
# pr:<workflow>.
side_paths() {
	local side="$1" kind rest
	kind="${side%%:*}"
	rest="${side#*:}"
	case "$kind" in
	filter)
		parse_filters "$WORKFLOW_DIR/${rest%%:*}" |
			awk -F'\t' -v f="${rest#*:}" '$1==f{print $2}'
		;;
	push) parse_push_paths "$WORKFLOW_DIR/$rest" ;;
	pr) parse_pr_paths "$WORKFLOW_DIR/$rest" ;;
	*) die "TWICE_WRITTEN side '$side' is not filter:<workflow>:<name>, push:<workflow> or pr:<workflow>" ;;
	esac
}

# side_label SIDE — SIDE as a reader finds it in the workflow file.
side_label() {
	local side="$1" rest="${1#*:}"
	case "${side%%:*}" in
	filter) printf "%s filter '%s'" "$WORKFLOW_DIR/${rest%%:*}" "${rest#*:}" ;;
	push) printf '%s on.push.paths' "$WORKFLOW_DIR/$rest" ;;
	pr) printf '%s on.pull_request.paths' "$WORKFLOW_DIR/$rest" ;;
	esac
}

# scoped_sorted SCOPE — stdin's lines under SCOPE (all of them when empty),
# sorted. Sorted so the comparison is order-insensitive: each list is kept in
# whatever order reads best beside its own comments.
scoped_sorted() {
	local scope="$1" line
	while IFS= read -r line; do
		if [[ -z "$scope" || "$line" == "$scope"* ]]; then
			printf '%s\n' "$line"
		fi
	done | LC_ALL=C sort
}

# assert_twice_written_agree — each TWICE_WRITTEN pair lists the same paths as a
# set. A diff either way is a bug: the shorter list skips its leg on a change the
# other runs, the longer one runs its leg on a change the other never classified.
# A side listing nothing fails too, since that is a stale entry — a renamed filter
# or a trigger list that was removed — and comparing it would report every path
# on the other side as a drift.
assert_twice_written_agree() {
	local entry left right scope rest left_raw right_raw left_paths right_paths empty
	for entry in "${TWICE_WRITTEN[@]}"; do
		left="${entry%%|*}"
		rest="${entry#*|}"
		right="${rest%%|*}"
		scope=''
		[[ "$rest" == *'|'* ]] && scope="${rest#*|}"
		# A read that fails is reported as one, not as an empty list: where
		# errexit is off (a caller testing this function's status), an empty
		# result would otherwise pass for the stale-entry case below.
		if ! left_raw="$(side_paths "$left")" || ! right_raw="$(side_paths "$right")"; then
			fail "could not read $(side_label "$left") or $(side_label "$right")."
			continue
		fi
		if [[ -z "$left_raw" || -z "$right_raw" ]]; then
			empty="$right"
			[[ -z "$left_raw" ]] && empty="$left"
			fail "TWICE_WRITTEN pairs $(side_label "$left") with $(side_label "$right"),
  but $(side_label "$empty") lists no paths.
  Drop the stale entry from scripts/ci/check-path-filters.sh, or fix the side if the
  list was renamed or moved."
			continue
		fi
		left_paths="$(scoped_sorted "$scope" <<<"$left_raw")"
		right_paths="$(scoped_sorted "$scope" <<<"$right_raw")"
		[[ "$left_paths" == "$right_paths" ]] && continue
		fail "$(side_label "$left") and $(side_label "$right")
  are one scoping decision written twice, but list different ${scope:+$scope }paths:
$(diff <(printf '%s\n' "$left_paths") <(printf '%s\n' "$right_paths") | sed 's/^/    /')
  '<' is only in the first, '>' only in the second. Whichever side lacks a path
  silently skips its leg on a change the other side runs, and nothing on the PR
  shows it (Q571). Make the two sets identical."
	done
}

# assert_twice_written_registered — every workflow that scopes a trigger with a
# path list beside another path list registers that trigger list. One list on
# its own has nothing to drift from (the q*-probe workflows scope their push leg
# to their own file and nothing else), so only a second list makes a pair.
# Pairs across two workflows cannot be discovered this way and are registered by
# hand; the shared-lane entry is one.
assert_twice_written_registered() {
	local workflow base side lists registered=() entry rest pr push filters
	for entry in "${TWICE_WRITTEN[@]}"; do
		rest="${entry#*|}"
		registered+=("${entry%%|*}" "${rest%%|*}")
	done
	for workflow in "$WORKFLOW_DIR"/*.yml; do
		base="$(basename "$workflow")"
		# Each read is checked, as in assert_twice_written_agree: an unchecked
		# failure reads as an empty list and skips the workflow silently.
		if ! pr="$(parse_pr_paths "$workflow")" ||
			! push="$(parse_push_paths "$workflow")" ||
			! filters="$(parse_filters "$workflow")"; then
			fail "could not read the path lists in $workflow."
			continue
		fi
		lists=0
		[[ -n "$pr" ]] && lists=$((lists + 1))
		[[ -n "$push" ]] && lists=$((lists + 1))
		[[ -n "$filters" ]] && lists=$((lists + 1))
		((lists >= 2)) || continue
		for side in "pr:$base" "push:$base"; do
			[[ "$side" == pr:* && -z "$pr" ]] && continue
			[[ "$side" == push:* && -z "$push" ]] && continue
			contains "$side" "${registered[@]}" && continue
			[[ "$side" == push:* ]] && is_cache_writer "$base" && continue
			fail "$(side_label "$side") duplicates a path list the same workflow
  writes elsewhere, and nothing checks that the two agree. Add a pair naming it to
  TWICE_WRITTEN in scripts/ci/check-path-filters.sh (Q574)."
		done
	done
}

# assert_globstar_placement FOUND... — every `filters:` pattern spells `**` where
# picomatch still expands it. Scoped to `filters:` blocks on purpose: picomatch is
# what dorny/paths-filter matches with, while `on.push.paths` is matched by
# GitHub's own trigger matcher, which reads the same pattern differently. Applying
# this rule to a push list could reject a pattern that works there.
assert_globstar_placement() {
	local key workflow filter name pattern
	for key in "$@"; do
		workflow="${key%%:*}"
		filter="${key#*:}"
		while IFS=$'\t' read -r name pattern; do
			[[ "$name" == "$filter" ]] || continue
			broken_globstar "$pattern" || continue
			fail "$WORKFLOW_DIR/$workflow filter '$filter' lists '$pattern', whose '**' does not globstar.
  dorny/paths-filter matches with picomatch, which expands '**' only as a whole path
  segment (or at the very start of a pattern). Beside other characters it collapses to
  a single '*' that cannot cross a '/', so this pattern reads as a recursive match and
  gates on nothing — and assertion 3 passes it, because its literal prefix exists
  (Q659). Did you mean '$(globstar_fix "$pattern")'?"
		done < <(parse_filters "$WORKFLOW_DIR/$workflow")
	done
}

# testdata_links — one "<link>\t<repo-relative target>" row per committed symlink
# under a testdata/ directory outside vendor/.
testdata_links() {
	local mode link
	while IFS=$'\t' read -r mode link; do
		[[ "$mode" == 120000* ]] || continue
		[[ "$link" == */testdata/* && "/$link" != */vendor/* ]] || continue
		printf '%s\t%s\n' "$link" "$(link_target "$link")"
	done < <(git ls-files -s)
}

# link_target LINK — the path LINK points at, relative to the repo root, resolved
# textually so a dangling link still names what it wants.
link_target() {
	local link="$1" raw segment segments out=()
	raw="$(readlink "$link")"
	IFS='/' read -r -a segments <<<"${link%/*}/$raw"
	for segment in "${segments[@]}"; do
		case "$segment" in
		'' | .) ;;
		..) unset 'out[-1]' ;;
		*) out+=("$segment") ;;
		esac
	done
	local IFS='/'
	printf '%s' "${out[*]}"
}

# link_filters LINK — the "<workflow>:<filter>" of every CI tier that runs a test
# in LINK's package, one per line. Untagged tests run in the unit tier and
# `integration`-tagged ones in the envtest tier.
link_filters() {
	local package="${1%%/testdata/*}" test_file unit=0 integration=0
	for test_file in "$package"/*_test.go; do
		[[ -e "$test_file" ]] || continue
		if grep -qE '^//go:build .*\bintegration\b' "$test_file"; then
			integration=1
		elif ! grep -q '^//go:build ' "$test_file"; then
			unit=1
		fi
	done
	((unit)) && printf 'unit-test.yml:code\n'
	((integration)) && printf 'integration-test.yml:code\n'
	return 0
}

# filter_covers KEY TARGET — true when filter KEY names TARGET, or a tree that
# holds it, whole.
filter_covers() {
	local key="$1" target="$2" name pattern
	while IFS=$'\t' read -r name pattern; do
		[[ "$name" == "${key#*:}" ]] || continue
		[[ "$pattern" == "$target" ]] && [[ ! -d "$target" ]] && return 0
		pattern_covers_dir "$pattern" "$target" && return 0
	done < <(parse_filters "$WORKFLOW_DIR/${key%%:*}")
	return 1
}

# assert_symlink_inputs_covered — go-test's out-of-module read gate makes a
# testdata/ symlink the only way a cached test reads a file outside its module,
# so the links are the list of inputs `<module>/**` cannot match.
assert_symlink_inputs_covered() {
	local link target key pattern seen=0
	while IFS=$'\t' read -r link target; do
		seen=1
		while IFS= read -r key; do
			filter_covers "$key" "$target" && continue
			pattern="$target"
			[[ -d "$target" ]] && pattern="$target/**"
			fail "$WORKFLOW_DIR/${key%%:*} filter '${key#*:}' does not cover '$target',
  which tests in ${link%%/testdata/*} read through the symlink $link.
  A change confined to '$target' would skip those tests and the gate would report
  green. Add \"- '$pattern'\" to the '${key#*:}' filter."
		done < <(link_filters "$link")
	done < <(testdata_links)
	((seen)) || fail "no committed testdata/ symlink found, so symlinked test inputs went unchecked.
  Either the last one is gone and this assertion can go too, or testdata_links in
  scripts/ci/check-path-filters.sh stopped matching them."
}

# is_cache_writer WORKFLOW — true when WORKFLOW is in CACHE_WRITERS.
is_cache_writer() {
	local entry
	for entry in "${CACHE_WRITERS[@]}"; do
		[[ "${entry%%|*}" == "$1" ]] && return 0
	done
	return 1
}

# assert_main_push_registered — the workflows that run on a push to main are
# exactly CACHE_WRITERS plus MAIN_PUSH.
assert_main_push_registered() {
	local workflow base branches found=() entry
	for workflow in "$WORKFLOW_DIR"/*.yml; do
		base="$(basename "$workflow")"
		if ! branches="$(parse_push_branches "$workflow")"; then
			fail "could not read on.push.branches in $workflow."
			continue
		fi
		grep -qxE 'main|\*\*?' <<<"$branches" || continue
		found+=("$base")
		is_cache_writer "$base" && continue
		contains "$base" "${MAIN_PUSH[@]}" && continue
		fail "$workflow runs on a push to main and is not registered.
  The merge queue tested that commit already, so the run repeats it on runners that
  open pull requests are waiting for. Drop the push leg, or add '$base' to MAIN_PUSH
  or CACHE_WRITERS in scripts/ci/check-path-filters.sh with what only a push can do."
	done
	for entry in "${CACHE_WRITERS[@]%%|*}" "${MAIN_PUSH[@]}"; do
		contains "$entry" "${found[@]:-}" && continue
		fail "scripts/ci/check-path-filters.sh registers '$entry' as running on a push to main,
  but it does not. Drop the stale entry, or restore the leg."
	done
}

# hashed_files FILE — the patterns every hashFiles() call in FILE names.
hashed_files() {
	awk '/hashFiles\(/ {
		sub(/.*hashFiles\(/, ""); sub(/\).*/, "")
		n = split($0, part, "\047")
		for (i = 2; i <= n; i += 2) print part[i]
	}' "$1" | LC_ALL=C sort -u
}

# assert_cache_writers_cover_keys — a changed key has no entry until main writes
# one, so a hashed file missing from the push list leaves every ref cold.
assert_cache_writers_cover_keys() {
	local entry workflow keyfile paths input
	for entry in "${CACHE_WRITERS[@]}"; do
		workflow="${entry%%|*}"
		keyfile="${entry#*|}"
		paths="$(parse_push_paths "$WORKFLOW_DIR/$workflow")"
		while IFS= read -r input; do
			grep -qxF -- "$input" <<<"$paths" && continue
			fail "$WORKFLOW_DIR/$workflow on.push.paths does not list '$input',
  which decides a cache key in $keyfile. After a change to it nothing on main would
  write the new entry, and every other ref would run cold."
		done < <(
			printf '.github/workflows/%s\n' "$workflow" "$keyfile" | LC_ALL=C sort -u
			hashed_files "$WORKFLOW_DIR/$keyfile"
		)
	done
}

# assert_daily_run — the daily run is what notices a path filter that misses an
# input, so it has to run what the filters skip and be seen when it fails.
assert_daily_run() {
	local workflow base name condition watched names=() events
	if ! watched="$(parse_events "$WORKFLOW_DIR/$DAILY_REPORTER" watches)" || [[ -z "$watched" ]]; then
		fail "could not read on.workflow_run.workflows in $WORKFLOW_DIR/$DAILY_REPORTER."
		return
	fi
	for workflow in "$WORKFLOW_DIR"/*.yml; do
		base="$(basename "$workflow")"
		if ! events="$(parse_events "$workflow" event)"; then
			fail "could not read the triggers in $workflow."
			continue
		fi
		grep -qx merge_group <<<"$events" || continue
		if ! grep -qx schedule <<<"$events"; then
			fail "$workflow runs in the merge queue and has no daily run.
  A path filter that misses an input skips its job in the queue too, so nothing
  would run it until a later change did. Add an on.schedule entry."
			continue
		fi
		while IFS= read -r condition; do
			[[ "$condition" == *"github.event_name != 'schedule'"* ]] && continue
			fail "$workflow classifies its daily run's diff, so the filters still decide which jobs run.
  Add \"if: github.event_name != 'schedule'\" to its paths-filter step."
		done < <(parse_events "$workflow" filter-if)
		while IFS= read -r condition; do
			[[ "$condition" == *"'merge_group'"* && "$condition" != *"'schedule'"* ]] || continue
			fail "$workflow has a job its daily run skips: its if: names merge_group and not schedule.
  The condition is: $condition"
		done < <(parse_events "$workflow" job-if)
		contains "$base" "${DAILY_SELF_REPORTED[@]}" && continue
		name="$(parse_events "$workflow" name)"
		if [[ -z "$name" ]]; then
			fail "$workflow has no name:, which is what $DAILY_REPORTER matches a run by."
			continue
		fi
		names+=("$name")
		grep -qxF -- "$name" <<<"$watched" && continue
		fail "$WORKFLOW_DIR/$DAILY_REPORTER does not list '$name', so a failed daily run of
  $base would be a red run that nobody is told about."
	done
	while IFS= read -r name; do
		contains "$name" "${names[@]:-}" && continue
		fail "$WORKFLOW_DIR/$DAILY_REPORTER lists '$name', which is no merge-queue workflow with a daily run.
  Drop the stale entry, or fix the name if the workflow was renamed."
	done <<<"$watched"
}

main() {
	ensure_pathfilters

	local modules=() found=() listed=() workflow filter module_dir
	capture_modules listed workspace_modules
	for module_dir in "${listed[@]}"; do
		# go.work reports './api'; the filters are repo-relative without the './'.
		modules+=("${module_dir#./}")
	done

	for workflow in "$WORKFLOW_DIR"/*.yml; do
		while IFS=$'\t' read -r filter _; do
			contains "$(basename "$workflow"):$filter" "${found[@]:-}" && continue
			found+=("$(basename "$workflow"):$filter")
		done < <(parse_filters "$workflow")
	done

	# Zero filters means the parser stopped matching, not that the workflows are
	# clean — fail loudly rather than reporting a vacuous pass.
	((${#found[@]} > 0)) || die "no 'filters:' block found under $WORKFLOW_DIR. Either the workflows no longer
  use dorny/paths-filter, or parse_filters in $0 has stopped matching them."

	echo "==> checking ${#found[@]} path filter(s) against ${#modules[@]} go.work module(s)"

	assert_registry_complete "${found[@]}"
	assert_module_coverage "${modules[@]}"
	assert_paths_live "${found[@]}"
	assert_twice_written_agree
	assert_twice_written_registered
	assert_globstar_placement "${found[@]}"
	assert_symlink_inputs_covered
	assert_main_push_registered
	assert_cache_writers_cover_keys
	assert_daily_run

	if ((failures > 0)); then
		echo >&2
		echo "path-filter check failed: $failures problem(s). See docs/development/testing.md" >&2
		echo "§ Path-gated workflows for why a skipped gate is worse than a failing one." >&2
		exit 1
	fi
	echo "path filters cover every go.work module and pin only live paths"
}

# Run main only when executed directly, so check-path-filters-test.sh can source
# this file to exercise the helpers against fixtures.
if [[ "${BASH_SOURCE[0]}" == "${0}" ]]; then
	main "$@"
fi
