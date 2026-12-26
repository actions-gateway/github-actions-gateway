#!/usr/bin/env bash
#
# Unit tests for scripts/ci/check-path-filters.sh. Every case breaks a fixture
# and asserts the gate catches it; fixtures rather than the tracked workflows,
# because the tracked ones are (and must stay) correct.
#
# Nine groups: parse_filters, pattern_covers_dir, literal_prefix, the module,
# registry and live-path assertions, the TWICE_WRITTEN pairs in each of their
# three shapes, the trigger-list parsers, globstar placement, symlinked test
# inputs, and what runs on main. The cases
# that matter most are the partial covers in group 2 (a false positive there
# leaves a module ungated) and the sound `**` shapes in group 7 (a false
# positive there fails the tracked tree, which carries '**.go').
#
# Runs under `make check` (via `make scripts-test`) and the CI shellcheck job.
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
# shellcheck source=scripts/lib/common.sh
source "$REPO_ROOT/scripts/lib/common.sh"
cd "$REPO_ROOT"
# Source the script under test for its helpers and assertions; the BASH_SOURCE
# guard there keeps main() from running against the tracked tree on source.
# shellcheck source=scripts/ci/check-path-filters.sh
source "$REPO_ROOT/scripts/ci/check-path-filters.sh"
# Build the parser once, here. Every helper below runs inside a command
# substitution, where ensure_pathfilters' built flag never reaches this shell,
# so without this each call re-links and rewrites the binary in place.
ensure_pathfilters

FIXTURE_ROOT="$REPO_ROOT/tmp/check-path-filters-test.$$"
trap 'rm -rf "$FIXTURE_ROOT"' EXIT INT TERM

fails=0

ok() { printf 'ok   %-42s %s\n' "$1" "$2"; }
bad() {
	printf 'FAIL %-42s %s\n' "$1" "$2" >&2
	fails=$((fails + 1))
}

# expect_eq NAME WANT GOT
expect_eq() {
	local name="$1" want="$2" got="$3"
	if [[ "$got" == "$want" ]]; then
		ok "$name" "= $(printf '%q' "$got")"
	else
		bad "$name" "want $(printf '%q' "$want") got $(printf '%q' "$got")"
	fi
}

# expect_covers NAME PATTERN DIR — the pattern gates DIR's whole tree.
expect_covers() {
	local name="$1" pattern="$2" dir="$3"
	if pattern_covers_dir "$pattern" "$dir"; then
		ok "$name" "'$pattern' covers $dir"
	else
		bad "$name" "'$pattern' should cover $dir"
	fi
}

# expect_no_cover NAME PATTERN DIR — the pattern leaves part of DIR ungated.
expect_no_cover() {
	local name="$1" pattern="$2" dir="$3"
	if pattern_covers_dir "$pattern" "$dir"; then
		bad "$name" "'$pattern' must NOT count as covering $dir"
	else
		ok "$name" "'$pattern' does not cover $dir"
	fi
}

# expect_assertion NAME WANT_FAILURES PATTERN COMMAND... — run an assertion from
# the script under test, then check how many problems it reported and that its
# output names PATTERN (empty to skip). Problems are counted from the report
# rather than the script's `failures` global: the assertion runs in a command
# substitution, so an increment there would not reach this shell, and the report
# is the contract a developer actually reads.
expect_assertion() {
	local name="$1" want="$2" pattern="$3"
	shift 3
	local out got
	out="$("$@" 2>&1)" || true
	got="$(grep -c '^ERROR: ' <<<"$out" || true)"
	if [[ "$got" != "$want" ]]; then
		bad "$name" "want $want failure(s) got $got"$'\n'"$out"
		return
	fi
	if [[ -n "$pattern" ]] && ! grep -q -- "$pattern" <<<"$out"; then
		bad "$name" "output did not mention $(printf '%q' "$pattern")"$'\n'"$out"
		return
	fi
	ok "$name" "$want failure(s)"
}

# --- 1. parsing ---------------------------------------------------------------

mkdir -p "$FIXTURE_ROOT/workflows"

# A block exercising every shape the real workflows use: a trailing comment after
# a quoted pattern, a comment-only line, two filters, and a dedent back to the
# `filters:` indentation that must end the block (the `- name:` step below it is
# a sibling key, not a pattern).
cat >"$FIXTURE_ROOT/workflows/parse.yml" <<'YAML'
jobs:
  changes:
    steps:
      - uses: dorny/paths-filter@v4
        with:
          filters: |
            code:
              # A comment line is not a pattern.
              - 'api/**'
              - 'cmd/**'          # trailing comments are not part of the pattern
            docs:
              - 'docs/**'
      - name: not a pattern
        run: echo hi
YAML

expect_eq parse-code-patterns "api/** cmd/**" \
	"$(parse_filters "$FIXTURE_ROOT/workflows/parse.yml" | awk -F'\t' '$1=="code"{printf "%s%s", sep, $2; sep=" "}')"
expect_eq parse-docs-patterns "docs/**" \
	"$(parse_filters "$FIXTURE_ROOT/workflows/parse.yml" | awk -F'\t' '$1=="docs"{print $2}')"
# The dedented step must not leak into the last filter, or the gate would try to
# stat a YAML key as a path.
expect_eq parse-stops-at-dedent 3 \
	"$(parse_filters "$FIXTURE_ROOT/workflows/parse.yml" | wc -l | tr -d ' ')"

# --- 2. coverage semantics ----------------------------------------------------

expect_covers covers-module-root 'api/**' 'api'
expect_covers covers-ancestor 'cmd/**' 'cmd/agc'
expect_covers covers-nested-module 'test/**' 'test/fakegithub'
expect_covers covers-everything '**' 'cmd/agc'

# A bare directory path matches the literal path and nothing beneath it: picomatch
# does not expand a directory to its tree, so this is NOT coverage.
expect_no_cover no-cover-bare-dir 'api' 'api'
# A filter naming a subdirectory leaves the rest of the module
# ungated. manifest-validate.yml uses exactly this pattern, deliberately.
expect_no_cover no-cover-subdir 'api/config/**' 'api'
# A sibling module is not covered by another's glob.
expect_no_cover no-cover-sibling 'broker/**' 'api'
# A prefix of the name, not of the path: 'scale/**' must not match 'scaleset'.
expect_no_cover no-cover-name-prefix 'scale/**' 'scaleset'
# An extglob prefix has an unknowable covered set, so it counts as no coverage
# rather than being assumed to match. No tracked filter uses one, but
# picomatch still accepts them.
expect_no_cover no-cover-extglob 'scripts/!(dogfood)/**' 'scripts/dogfood'

# --- 3. literal prefixes ------------------------------------------------------

expect_eq prefix-recursive-glob 'api' "$(literal_prefix 'api/**')"
expect_eq prefix-single-glob 'scripts' "$(literal_prefix 'scripts/*')"
expect_eq prefix-extglob 'scripts' "$(literal_prefix 'scripts/!(dogfood)/**')"
expect_eq prefix-literal-file 'go.work' "$(literal_prefix 'go.work')"
expect_eq prefix-nested-literal 'charts/actions-gateway/templates' "$(literal_prefix 'charts/actions-gateway/templates/**')"
# Leading-** patterns pin no path at all, so there is nothing to verify.
expect_eq prefix-leading-glob '' "$(literal_prefix '**/go.mod')"
expect_eq prefix-suffix-glob '' "$(literal_prefix '**.go')"
# A glob inside a single segment pins no whole segment either.
expect_eq prefix-partial-segment '' "$(literal_prefix 'Makefile*')"

# --- 4. the assertions fail when they should ----------------------------------

# Point the assertions at a fixture workflow dir and registry. Both are plain
# globals in the script under test, so a test can substitute them without the
# production script carrying a test-only seam.
cat >"$FIXTURE_ROOT/workflows/gate.yml" <<'YAML'
jobs:
  changes:
    steps:
      - uses: dorny/paths-filter@v4
        with:
          filters: |
            code:
              - 'api/**'
              - 'go.work'
            extra:
              - 'scripts/definitely-not-a-real-script.sh'
YAML

WORKFLOW_DIR="$FIXTURE_ROOT/workflows"
WORKSPACE_FILTERS=('gate.yml:code')
NARROW_FILTERS=('gate.yml:extra')

# The gate's target: a module in the workspace that a workspace-covering
# filter does not list. One failure per uncovered module, naming the module and
# the pattern to add.
expect_assertion coverage-fails-on-missing-module 1 "does not cover go.work module 'broker'" \
	assert_module_coverage api broker
expect_assertion coverage-names-the-fix 1 "- 'broker/\*\*'" \
	assert_module_coverage broker
# A module the filter does list passes.
expect_assertion coverage-passes-when-covered 0 '' assert_module_coverage api
# Coverage is per (filter, module), so two gaps report two failures rather than
# stopping at the first — one run lists everything to add.
expect_assertion coverage-reports-every-gap 2 '' assert_module_coverage broker githubapp

# An unregistered filter must fail: that is what stops a new workflow from
# quietly shipping a filter nobody classified.
expect_assertion registry-fails-on-unregistered 1 "does not know about" \
	assert_registry_complete 'gate.yml:code' 'gate.yml:extra' 'gate.yml:surprise'
# A stale registry entry fails too, so a renamed filter cannot leave the registry
# asserting coverage on a filter that no longer exists.
expect_assertion registry-fails-on-stale 1 'declares no such filter' \
	assert_registry_complete 'gate.yml:code'
expect_assertion registry-passes-when-exact 0 '' \
	assert_registry_complete 'gate.yml:code' 'gate.yml:extra'

# A pattern whose path is gone matches nothing, silently narrowing its gate.
expect_assertion paths-fails-on-dead-path 1 'does not exist' assert_paths_live 'gate.yml:extra'
# 'api/**' and 'go.work' both resolve in this repo.
expect_assertion paths-passes-on-live-paths 0 '' assert_paths_live 'gate.yml:code'

# --- 5. twice-written lists must agree ----------------------------------------

# Two lanes over one reusable workflow. `kindnet` names three script groups, and
# each `calico-*` fixture differs from it in exactly one way.
cat >"$FIXTURE_ROOT/workflows/lanes.yml" <<'YAML'
jobs:
  changes:
    steps:
      - uses: dorny/paths-filter@v4
        with:
          filters: |
            kindnet:
              - 'cmd/**'
              - 'scripts/e2e/**'
              - 'scripts/fetch/**'
              - 'scripts/lib/**'
            calico-same:
              - 'cmd/gmc/**'
              - 'scripts/lib/**'
              - 'scripts/e2e/**'
              - 'scripts/fetch/**'
            calico-short:
              - 'cmd/gmc/**'
              - 'scripts/e2e/**'
YAML

TWICE_WRITTEN=('filter:lanes.yml:kindnet|filter:lanes.yml:calico-same|scripts/')
# Agreement is on the scripts/ patterns as a SET: listing order differs above,
# and the non-scripts patterns differ deliberately — that is what makes the
# calico lane narrower than the kindnet one everywhere but scripts/.
expect_assertion lanes-pass-when-sets-match 0 '' assert_twice_written_agree
# Without the scope the same pair fails on the cmd/ patterns, which is what the
# scope exists to set aside.
TWICE_WRITTEN=('filter:lanes.yml:kindnet|filter:lanes.yml:calico-same')
expect_assertion lanes-unscoped-compares-everything 1 'cmd/gmc/\*\*' assert_twice_written_agree

# The second lane names a subset, so a scripts/fetch/ change runs
# one lane and skips the other.
TWICE_WRITTEN=('filter:lanes.yml:kindnet|filter:lanes.yml:calico-short|scripts/')
expect_assertion lanes-fail-on-subset 1 'different scripts/ paths' assert_twice_written_agree
expect_assertion lanes-name-the-missing-pattern 1 'scripts/fetch/\*\*' assert_twice_written_agree
# Asymmetry is a failure in both directions — an extra pattern runs a lane on a
# change it does not exercise, which is how the two lists drift apart again.
TWICE_WRITTEN=('filter:lanes.yml:calico-short|filter:lanes.yml:kindnet|scripts/')
expect_assertion lanes-fail-on-superset 1 'different scripts/ paths' assert_twice_written_agree

# A side that lists nothing is a stale entry, reported as one rather than as a
# drift naming every path on the other side.
TWICE_WRITTEN=('filter:lanes.yml:kindnet|filter:lanes.yml:renamed')
expect_assertion twice-fails-on-stale-side 1 "filter 'renamed' lists no paths" assert_twice_written_agree
# A side that cannot be read at all is not a stale entry, and must not be
# reported as one: this harness calls the assertion with errexit off, which is
# where a failed parse would otherwise come back as an empty list.
TWICE_WRITTEN=('filter:lanes.yml:kindnet|filter:no-such-workflow.yml:calico')
expect_assertion twice-fails-on-unreadable-side 1 'could not read' assert_twice_written_agree

# The autoscaler-drift.yml shape, spelled with an anchor so the
# shared patterns are written once. The parser must splice the alias into each
# arm, or every assertion over those arms would miss the shared patterns.
cat >"$FIXTURE_ROOT/workflows/anchor.yml" <<'YAML'
jobs:
  changes:
    steps:
      - uses: dorny/paths-filter@v4
        with:
          filters: |
            shared: &shared
              - 'scripts/fetch/**'
              - 'scripts/lib/**'
            left:
              - *shared
              - 'test/left/**'
YAML
expect_eq parse-splices-an-anchor "scripts/fetch/** scripts/lib/** test/left/**" \
	"$(side_paths 'filter:anchor.yml:left' | tr '\n' ' ' | sed 's/ $//')"

# --- 6. trigger path lists: parsing, agreement, and registration --------------

# The real shape: `pull_request:` bare (so `gate` always reports), a push leg
# scoped by paths, and a `changes` filter classifying PRs. `on.push.paths` is
# real YAML, not the nested string `filters:` uses, so it needs its own parser —
# these cases pin what it must and must not pick up.
cat >"$FIXTURE_ROOT/workflows/push.yml" <<'YAML'
on:
  pull_request:
  push:
    branches: [main]
    paths:
      - 'cmd/**'
      # A comment is not a path.
      - 'scripts/e2e/**'
  workflow_dispatch:
    inputs:
      runner:
        description: 'not a path'
        type: string

jobs:
  changes:
    steps:
      - uses: dorny/paths-filter@v4
        with:
          filters: |
            same:
              - 'scripts/e2e/**'
              - 'cmd/**'
            short:
              - 'cmd/**'
            extra:
              - 'cmd/**'
              - 'scripts/e2e/**'
              - 'scripts/fetch/**'
YAML

expect_eq push-paths-parsed "cmd/** scripts/e2e/**" \
	"$(parse_push_paths "$FIXTURE_ROOT/workflows/push.yml" | tr '\n' ' ' | sed 's/ $//')"
# workflow_dispatch's inputs sit deeper than `paths:` and must not leak in, and
# `branches:` is a sibling key rather than a list item.
expect_eq push-paths-count 2 \
	"$(parse_push_paths "$FIXTURE_ROOT/workflows/push.yml" | wc -l | tr -d ' ')"
# A workflow with no push-paths list yields nothing rather than erroring.
expect_eq push-paths-absent '' "$(parse_push_paths "$FIXTURE_ROOT/workflows/parse.yml")"

WORKFLOW_DIR="$FIXTURE_ROOT/workflows"
TWICE_WRITTEN=('push:push.yml|filter:push.yml:same')
# Order need not agree — the filter lists the same two paths reversed.
expect_assertion push-passes-when-sets-match 0 '' assert_twice_written_agree

# The filter gained paths the push list did not, so
# merging one of them skips the post-merge leg while every PR looked correct.
TWICE_WRITTEN=('push:push.yml|filter:push.yml:extra')
expect_assertion push-fails-on-filter-only 1 'one scoping decision written twice' assert_twice_written_agree
expect_assertion push-names-the-missing-path 1 'scripts/fetch/\*\*' assert_twice_written_agree
# And the mirror: a push-only path runs the post-merge leg on a change the PR
# leg never classified as relevant.
TWICE_WRITTEN=('push:push.yml|filter:push.yml:short')
expect_assertion push-fails-on-push-only 1 'one scoping decision written twice' assert_twice_written_agree

# Both legs scoped by their own trigger list, the
# way dockerfile-lint.yml and the four docs-tier workflows are. `drifted` is the
# same workflow with one path added to its PR leg only.
cat >"$FIXTURE_ROOT/workflows/prpush.yml" <<'YAML'
on:
  pull_request:
    paths:
      - '**/Dockerfile'
      - '.hadolint.yaml'
  merge_group:
  push:
    branches: [main]
    paths:
      - '.hadolint.yaml'
      - '**/Dockerfile'
YAML
cat >"$FIXTURE_ROOT/workflows/drifted.yml" <<'YAML'
on:
  pull_request:
    paths:
      - '**/Dockerfile'
      - '.hadolint.yaml'
      - 'scripts/lib/**'
  push:
    branches: [main]
    paths:
      - '**/Dockerfile'
      - '.hadolint.yaml'
YAML

expect_eq pr-paths-parsed "**/Dockerfile .hadolint.yaml" \
	"$(parse_pr_paths "$FIXTURE_ROOT/workflows/prpush.yml" | tr '\n' ' ' | sed 's/ $//')"
# push.yml's `pull_request:` is bare, so it has no PR list to report.
expect_eq pr-paths-absent '' "$(parse_pr_paths "$FIXTURE_ROOT/workflows/push.yml")"

TWICE_WRITTEN=('pr:prpush.yml|push:prpush.yml')
expect_assertion prpush-passes-when-sets-match 0 '' assert_twice_written_agree
TWICE_WRITTEN=('pr:drifted.yml|push:drifted.yml')
expect_assertion prpush-fails-on-pr-only 1 'scripts/lib/\*\*' assert_twice_written_agree

# Registration. Each fixture directory holds exactly the workflows a case needs,
# since the assertion walks every workflow in WORKFLOW_DIR.
mkdir -p "$FIXTURE_ROOT/reg-pair" "$FIXTURE_ROOT/reg-single"
cp "$FIXTURE_ROOT/workflows/prpush.yml" "$FIXTURE_ROOT/workflows/push.yml" "$FIXTURE_ROOT/reg-pair/"
WORKFLOW_DIR="$FIXTURE_ROOT/reg-pair"
# prpush.yml's two trigger lists and push.yml's push list, all unregistered.
TWICE_WRITTEN=()
expect_assertion registered-fails-on-every-unlisted-side 3 'Add a pair naming it' \
	assert_twice_written_registered
TWICE_WRITTEN=('pr:prpush.yml|push:prpush.yml' 'push:push.yml|filter:push.yml:same')
expect_assertion registered-passes-when-listed 0 '' assert_twice_written_registered
# Registering one side of a pair is not enough: the other is still unchecked.
TWICE_WRITTEN=('push:push.yml|filter:push.yml:same')
expect_assertion registered-names-the-missing-side 2 'prpush.yml on.pull_request.paths' \
	assert_twice_written_registered

# A lone trigger list has nothing to drift from — the q*-probe workflows scope
# their push leg to their own file — so demanding a pair for it would be noise.
cat >"$FIXTURE_ROOT/reg-single/probe.yml" <<'YAML'
on:
  push:
    paths: [".github/workflows/probe.yml"]
YAML
WORKFLOW_DIR="$FIXTURE_ROOT/reg-single"
TWICE_WRITTEN=()
expect_assertion registered-ignores-a-single-list 0 '' assert_twice_written_registered

# A parser that dies must fail the workflow, not skip it: read unchecked, a kill
# is an empty list, and an empty list is "nothing to register". The stub exits
# the way a SIGKILLed process does.
printf '#!/usr/bin/env bash\nexit 137\n' >"$FIXTURE_ROOT/dead-parser"
chmod +x "$FIXTURE_ROOT/dead-parser"
WORKFLOW_DIR="$FIXTURE_ROOT/reg-pair"
with_dead_parser() {
	local PATHFILTERS_BIN="$FIXTURE_ROOT/dead-parser"
	"$@"
}
expect_assertion registered-fails-closed-on-a-dead-parser 2 'could not read' \
	with_dead_parser assert_twice_written_registered

# --- 7. `**` must sit where picomatch still expands it ------------------------

# The boundary is the whole content of this assertion, so it is pinned from both
# sides. Sound shapes first — a false positive here would fail the tracked tree,
# and '**.go' is what plan-hygiene.yml's `plan` filter carries today.
expect_globstar_ok() {
	local name="$1" pattern="$2"
	if broken_globstar "$pattern"; then
		bad "$name" "'$pattern' must NOT be flagged"
	else
		ok "$name" "'$pattern' globstars"
	fi
}

# expect_globstar_broken NAME PATTERN WANT_FIX
expect_globstar_broken() {
	local name="$1" pattern="$2" want="$3"
	if ! broken_globstar "$pattern"; then
		bad "$name" "'$pattern' should be flagged"
		return
	fi
	expect_eq "$name" "$want" "$(globstar_fix "$pattern")"
}

expect_globstar_ok globstar-whole-segment 'cmd/**/*.go'
expect_globstar_ok globstar-leading-segment '**/*.go'
expect_globstar_ok globstar-leading-suffix '**.go'
expect_globstar_ok globstar-leading-named '**/go.mod'
expect_globstar_ok globstar-trailing 'api/**'
expect_globstar_ok globstar-bare '**'
expect_globstar_ok globstar-nested 'charts/**/templates/**'
# No `**` at all cannot degrade one. A lone `*` matches nothing useful here, but
# that is a different defect and not this assertion's business.
expect_globstar_ok globstar-absent '*.go'
expect_globstar_ok globstar-literal 'go.work'

# A mid-pattern `**` beside non-'/' characters.
expect_globstar_broken globstar-mid-pattern 'cmd/**.go' 'cmd/**/*.go'
expect_globstar_broken globstar-deep 'cmd/agc/**.go' 'cmd/agc/**/*.go'
# A prefix on the globstar degrades it just the same, leading or not.
expect_globstar_broken globstar-mid-prefixed 'cmd/x**/y' 'cmd/x**/*/y'
expect_globstar_broken globstar-leading-prefixed 'x**/y' 'x**/*/y'

# And the assertion itself, over a fixture holding one degraded pattern beside
# three sound controls — the injected defect must be the only thing it reports.
cat >"$FIXTURE_ROOT/workflows/globstar.yml" <<'YAML'
jobs:
  changes:
    steps:
      - uses: dorny/paths-filter@v4
        with:
          filters: |
            sound:
              - 'cmd/**/*.go'
              - '**/*.go'
              - '**.go'
              - '*.go'
            degraded:
              - 'cmd/**.go'
YAML

WORKFLOW_DIR="$FIXTURE_ROOT/workflows"
expect_assertion globstar-passes-sound-patterns 0 '' \
	assert_globstar_placement 'globstar.yml:sound'
expect_assertion globstar-fails-on-degraded 1 'does not globstar' \
	assert_globstar_placement 'globstar.yml:degraded'
expect_assertion globstar-names-the-fix 1 "cmd/\*\*/\*\.go" \
	assert_globstar_placement 'globstar.yml:degraded'

# --- 8. symlinked test inputs reach the filter of the tier that reads them -----

# A repository of its own, since the assertion lists links with `git ls-files`.
# `mod/both` holds a test of each tier; the vendored link must be ignored.
LINK_ROOT="$FIXTURE_ROOT/links"
mkdir -p "$LINK_ROOT"/{data/tree,mod/unit/testdata,mod/envtest/testdata,mod/both/testdata,vendor/dep/testdata,workflows}
touch "$LINK_ROOT/data/tree/a.yaml" "$LINK_ROOT/data/one.json"
printf 'package unit\n' >"$LINK_ROOT/mod/unit/a_test.go"
printf '//go:build integration\n\npackage envtest\n' >"$LINK_ROOT/mod/envtest/a_test.go"
cp "$LINK_ROOT/mod/unit/a_test.go" "$LINK_ROOT/mod/both/a_test.go"
cp "$LINK_ROOT/mod/envtest/a_test.go" "$LINK_ROOT/mod/both/b_test.go"
ln -s ../../../data/one.json "$LINK_ROOT/mod/unit/testdata/one.json"
ln -s ../../../data/tree "$LINK_ROOT/mod/envtest/testdata/tree"
ln -s ../../../data/tree "$LINK_ROOT/mod/both/testdata/tree"
ln -s ../../../data/uncovered "$LINK_ROOT/vendor/dep/testdata/x"
git -C "$LINK_ROOT" init -q
git -C "$LINK_ROOT" add mod vendor

# write_link_filters UNIT_PATTERN INTEGRATION_PATTERN — the two tiers' filters.
write_link_filters() {
	local tier pattern="$1"
	for tier in unit-test integration-test; do
		printf "jobs:\n  c:\n    steps:\n      - with:\n          filters: |\n            code:\n              - '%s'\n            other:\n              - 'data/**'\n" \
			"$pattern" >"$LINK_ROOT/workflows/$tier.yml"
		pattern="$2"
	done
}
in_link_repo() {
	(cd "$LINK_ROOT" && "$@")
}
WORKFLOW_DIR=workflows

expect_eq links-list-targets "mod/both/testdata/tree=data/tree mod/envtest/testdata/tree=data/tree mod/unit/testdata/one.json=data/one.json" \
	"$(in_link_repo testdata_links | tr '\t\n' '= ' | sed 's/ $//')"
write_link_filters 'data/**' 'data/tree/**'
expect_assertion links-pass-when-covered 0 '' in_link_repo assert_symlink_inputs_covered
# `other` lists data/** in every case below, so a pattern under the wrong filter
# must not count.
write_link_filters 'data/tree/**' 'data/**'
expect_assertion links-fail-on-uncovered-file 1 "- 'data/one.json'" in_link_repo assert_symlink_inputs_covered
write_link_filters 'data/one.json' 'data/**'
expect_assertion links-fail-on-uncovered-tree 1 "- 'data/tree/\*\*'" in_link_repo assert_symlink_inputs_covered
# Both packages holding an integration test, and neither tier's unit filter.
write_link_filters 'data/**' 'go.work'
expect_assertion links-fail-per-integration-package 2 'integration-test.yml filter' in_link_repo assert_symlink_inputs_covered
# A bare directory pattern matches none of the files under it.
write_link_filters 'data/**' 'data/tree'
expect_assertion links-fail-on-bare-dir-pattern 2 '' in_link_repo assert_symlink_inputs_covered
git -C "$LINK_ROOT" rm -rq --cached mod
expect_assertion links-fail-when-none-found 1 'no committed testdata/ symlink' in_link_repo assert_symlink_inputs_covered

# --- 9. what runs on main -----------------------------------------------------

mkdir -p "$FIXTURE_ROOT/main-push"
WORKFLOW_DIR="$FIXTURE_ROOT/main-push"
cat >"$WORKFLOW_DIR/writer.yml" <<'YAML'
on:
  merge_group:
  push:
    branches: [main]
    paths:
      - 'go.work'
      - '.github/workflows/writer.yml'
jobs:
  a:
    steps:
      - with:
          key: go-${{ runner.os }}-${{ hashFiles('go.work', 'vendor/modules.txt') }}
YAML
printf 'on:\n  push:\n    branches: [main]\n' >"$WORKFLOW_DIR/pages.yml"
printf "on:\n  push:\n    tags: ['v*']\n" >"$WORKFLOW_DIR/tagged.yml"
printf 'on:\n  merge_group:\n' >"$WORKFLOW_DIR/queued.yml"

CACHE_WRITERS=('writer.yml') MAIN_PUSH=('pages.yml')
expect_assertion main-push-passes-when-registered 0 '' assert_main_push_registered
MAIN_PUSH=()
expect_assertion main-push-fails-on-unregistered 1 'pages.yml runs on a push to main' assert_main_push_registered
MAIN_PUSH=('pages.yml' 'queued.yml')
expect_assertion main-push-fails-on-stale-entry 1 "registers 'queued.yml'" assert_main_push_registered
MAIN_PUSH=('pages.yml')
printf 'on:\n  push:\n' >"$WORKFLOW_DIR/unfiltered.yml"
expect_assertion main-push-fails-on-a-push-to-any-branch 1 'unfiltered.yml runs on a push to main' assert_main_push_registered
rm "$WORKFLOW_DIR/unfiltered.yml"

expect_eq hashed-files-lists-every-argument "go.work vendor/modules.txt" \
	"$(hashed_files "$WORKFLOW_DIR/writer.yml" | tr '\n' ' ' | sed 's/ $//')"
expect_assertion cache-writer-fails-on-unlisted-key-input 1 "does not list 'vendor/modules.txt'" \
	assert_cache_writers_cover_keys
# The keys can sit in a reusable workflow, which is then an input itself.
CACHE_WRITERS=('pages.yml|writer.yml')
expect_assertion cache-writer-reads-the-key-file 4 "writer.yml'" assert_cache_writers_cover_keys
printf "      - 'vendor/modules.txt'\n" >"$FIXTURE_ROOT/extra-path"
sed -i.bak "/^      - 'go.work'/r $FIXTURE_ROOT/extra-path" "$WORKFLOW_DIR/writer.yml"
CACHE_WRITERS=('writer.yml')
expect_assertion cache-writer-passes-when-covered 0 '' assert_cache_writers_cover_keys
# A cache writer's push list is not a second copy of a filter.
TWICE_WRITTEN=()
cp "$FIXTURE_ROOT/reg-pair/push.yml" "$WORKFLOW_DIR/writer.yml"
expect_assertion cache-writer-needs-no-twice-written-entry 0 '' assert_twice_written_registered

# --- 10. the daily run --------------------------------------------------------

mkdir -p "$FIXTURE_ROOT/daily"
WORKFLOW_DIR="$FIXTURE_ROOT/daily"
DAILY_REPORTER='report.yml' DAILY_SELF_REPORTED=('self.yml')

# write_daily FILE NAME FILTER_IF JOB_IF [EVENT] — a merge-queue workflow; an
# empty NAME, FILTER_IF or EVENT omits that key.
write_daily() {
	local file="$1" name="$2" filter_if="$3" job_if="$4" event="${5-schedule}"
	{
		[[ -z "$name" ]] || printf 'name: %s\n' "$name"
		printf 'on:\n  merge_group:\n'
		[[ -z "$event" ]] || printf "  %s:\n    - cron: '1 5 * * *'\n" "$event"
		printf 'jobs:\n  changes:\n    steps:\n      - uses: dorny/paths-filter@v4\n'
		[[ -z "$filter_if" ]] || printf '        if: %s\n' "$filter_if"
		printf "        with:\n          filters: |\n            code:\n              - 'a/**'\n"
		printf '  heavy:\n    if: %s\n' "$job_if"
	} >"$WORKFLOW_DIR/$file"
}
write_reporter() {
	printf 'on:\n  workflow_run:\n    workflows: [%s]\njobs: {}\n' "$1" >"$WORKFLOW_DIR/report.yml"
}
SKIP="github.event_name != 'schedule'"
QUEUED="needs.changes.outputs.code == 'true' && github.event_name == 'merge_group'"
# A workflow with no merge-queue leg needs no daily run.
printf 'on:\n  push:\n' >"$WORKFLOW_DIR/pushed.yml"
write_daily self.yml '' "$SKIP" "needs.changes.outputs.code == 'true'"
write_reporter 'suite (one)'

write_daily suite.yml 'suite (one)' "$SKIP" "($QUEUED) || github.event_name == 'schedule'"
expect_assertion daily-passes-when-complete 0 '' assert_daily_run
write_daily suite.yml 'suite (one)' "$SKIP" "needs.changes.outputs.code == 'true'" ''
expect_assertion daily-fails-without-a-schedule 2 'suite.yml runs in the merge queue and has no daily run' assert_daily_run
write_daily suite.yml 'suite (one)' '' "needs.changes.outputs.code == 'true'"
expect_assertion daily-fails-when-the-filter-still-runs 1 "suite.yml classifies its daily run's diff" assert_daily_run
write_daily suite.yml 'suite (one)' "$SKIP" "$QUEUED"
expect_assertion daily-fails-on-a-queue-only-job 1 'suite.yml has a job its daily run skips' assert_daily_run
write_daily suite.yml '' "$SKIP" "needs.changes.outputs.code == 'true'"
expect_assertion daily-fails-on-an-unnamed-workflow 2 'suite.yml has no name:' assert_daily_run
write_daily suite.yml 'renamed' "$SKIP" "needs.changes.outputs.code == 'true'"
expect_assertion daily-fails-on-an-unreported-workflow 2 "does not list 'renamed'" assert_daily_run
expect_assertion daily-fails-on-a-stale-reporter-entry 2 "lists 'suite (one)', which is no" assert_daily_run
printf 'on:\n  push:\n' >"$WORKFLOW_DIR/report.yml"
expect_assertion daily-fails-when-nothing-reports 1 'could not read on.workflow_run.workflows' assert_daily_run

# --- 11. the tracked workflows pass -------------------------------------------

# End-to-end against the real tree, in a subshell so the fixture globals above
# cannot leak into it. This is the same verdict `make path-filters-check` gives;
# it is cheap enough to assert here too.
#
# Unlike the fixtures above, this reads live state, so its failure need not be
# the condition asserted. Keep the report: "re-run it yourself" is no help in CI,
# and none at all if the cause was transient.
tracked_rc=0
tracked_out="$( (scripts/ci/check-path-filters.sh 2>&1) )" || tracked_rc=$?
die_if_killed tracked-workflows-pass "$tracked_rc"
if ((tracked_rc == 0)); then
	ok tracked-workflows-pass 'make path-filters-check is green'
else
	bad tracked-workflows-pass "scripts/ci/check-path-filters.sh exited $tracked_rc"
	printf '%s\n' "$tracked_out" >&2
fi

if ((fails > 0)); then
	printf '\ncheck-path-filters-test: %d assertion(s) failed\n' "$fails" >&2
	exit 1
fi
printf '\ncheck-path-filters-test: all assertions passed\n'
