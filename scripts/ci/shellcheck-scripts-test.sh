#!/usr/bin/env bash
#
# Unit tests for the file-selection helpers scripts/ci/shellcheck-scripts.sh
# runs on (Q432): select_present_files (existence filter, de-dupe, order) and
# the script_candidates + select_present_files pair end-to-end against a
# throwaway git repo. The regression they lock down is coverage, not style — the
# gate used to list `--cached` only, so a newly written script was skipped and
# its first `make check` was a false green.
#
# git_candidates and select_present_files live in scripts/lib/common.sh since
# Q619 swept the same query into the doc-link, conflict-marker and plan-ref
# gates, so these assertions now defend all four. Runs under `make check` (via
# `make scripts-test`) and the CI shellcheck job.
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
cd "$REPO_ROOT"
# Source the script under test for its helpers; the BASH_SOURCE guard there
# keeps main() from running (and shellcheck from being required) on source.
# shellcheck source=scripts/ci/shellcheck-scripts.sh
source "$REPO_ROOT/scripts/ci/shellcheck-scripts.sh"

FIXTURE_DIR="$REPO_ROOT/tmp/shellcheck-scripts-test.$$"
mkdir -p "$FIXTURE_DIR"
trap 'rm -rf "$FIXTURE_DIR"' EXIT INT TERM

fails=0

# expect NAME WANT GOT — assert two newline-joined path lists match exactly.
expect() {
	local name="$1" want="$2" got="$3"
	if [[ "$got" == "$want" ]]; then
		printf 'ok   %-28s -> [%s]\n' "$name" "${got//$'\n'/ }"
	else
		printf 'FAIL %-28s want=[%s] got=[%s]\n' "$name" "${want//$'\n'/ }" "${got//$'\n'/ }" >&2
		fails=$((fails + 1))
	fi
}

# --- select_present_files: existence filter, de-dupe, order ------------------------

SELECT_DIR="$FIXTURE_DIR/select"
mkdir -p "$SELECT_DIR/sub"
: >"$SELECT_DIR/a.sh"
: >"$SELECT_DIR/sub/b.sh"
mkdir -p "$SELECT_DIR/adir.sh" # a directory, not a script

(
	cd "$SELECT_DIR"
	expect keeps-existing $'a.sh\nsub/b.sh' "$(printf 'a.sh\nsub/b.sh\n' | select_present_files)"
	# A deleted-but-tracked path is still listed by `git ls-files --cached`;
	# passing it to shellcheck would fail the gate on a file nobody can read.
	expect drops-missing 'a.sh' "$(printf 'a.sh\ngone.sh\n' | select_present_files)"
	# An unmerged path is listed once per merge stage.
	expect dedupes-merge-stages $'a.sh\nsub/b.sh' \
		"$(printf 'a.sh\na.sh\na.sh\nsub/b.sh\n' | select_present_files)"
	expect skips-blank-lines 'a.sh' "$(printf '\na.sh\n\n' | select_present_files)"
	expect drops-directories '' "$(printf 'adir.sh\n' | select_present_files)"
	expect empty-input '' "$(printf '' | select_present_files)"
	# Order is input order, so the shellcheck arg list stays reproducible.
	expect preserves-order $'sub/b.sh\na.sh' "$(printf 'sub/b.sh\na.sh\n' | select_present_files)"
)

# --- script_candidates + select_present_files against a real git repo --------------

# A throwaway repo covering every state the gate has to classify: tracked,
# tracked-in-a-subdir, untracked-and-not-ignored, untracked-but-gitignored,
# deleted-but-tracked, scripts outside scripts/ that must match (Q1088), plus
# non-.sh, vendored and testdata paths that must not.
GIT_DIR_FIXTURE="$FIXTURE_DIR/repo"
mkdir -p "$GIT_DIR_FIXTURE/scripts/lib" "$GIT_DIR_FIXTURE/docs/examples" \
	"$GIT_DIR_FIXTURE/vendor/x" "$GIT_DIR_FIXTURE/tools/vendor/y" \
	"$GIT_DIR_FIXTURE/cmd/a/testdata"
(
	cd "$GIT_DIR_FIXTURE"
	git init -q -b main .
	# Q820: no detached maintenance racing the next command in a fixture repo.
	git config maintenance.auto false
	printf 'scripts/scratch.sh\n' >.gitignore
	: >scripts/tracked.sh
	: >scripts/deleted.sh
	: >scripts/lib/nested.sh
	: >scripts/notes.txt
	: >toplevel.sh
	: >docs/examples/operator.sh
	: >vendor/x/vendored.sh
	: >tools/vendor/y/nested-vendored.sh
	: >cmd/a/testdata/fixture.sh
	git add -A >/dev/null
	git -c user.name=test -c user.email=test@example.com commit -qm init --no-verify
	rm scripts/deleted.sh # tracked in HEAD, absent from the worktree
	: >scripts/untracked.sh
	: >scripts/scratch.sh # untracked AND gitignored
	: >scripts/lib/untracked-nested.sh
	: >docs/examples/untracked-operator.sh
)

got="$( (cd "$GIT_DIR_FIXTURE" && script_candidates | select_present_files | LC_ALL=C sort) )"
want=$'docs/examples/operator.sh\ndocs/examples/untracked-operator.sh\nscripts/lib/nested.sh\nscripts/lib/untracked-nested.sh\nscripts/tracked.sh\nscripts/untracked.sh\ntoplevel.sh'
expect git-repo-selection "$want" "$got"

# --- the real worktree: every tracked script stays covered ------------------

# Whatever else the new candidate query adds, it must not drop a path the old
# tracked-only query linted.
missing="$(
	comm -23 \
		<(git ls-files 'scripts/*.sh' | select_present_files | LC_ALL=C sort) \
		<(script_candidates | select_present_files | LC_ALL=C sort)
)"
expect real-tree-covers-tracked '' "$missing"

# A failing candidate query must surface, not degrade the gate to a silent "no
# scripts to shellcheck" pass — that is the same false-green shape as Q432
# itself. select_present_files drains all of stdin, so pipefail sees the real status
# instead of a SIGPIPE from an early return.
failing_candidates() {
	printf 'scripts/ci/shellcheck-scripts.sh\n'
	return 3
}
rc=0
(
	set -o pipefail
	failing_candidates | select_present_files
) >/dev/null || rc=$?
expect propagates-candidate-failure 3 "$rc"

if [[ -z "$(script_candidates | select_present_files)" ]]; then
	printf 'FAIL %-28s real worktree selected no scripts\n' real-tree-non-empty >&2
	fails=$((fails + 1))
else
	printf 'ok   %-28s -> %s script(s)\n' real-tree-non-empty \
		"$(script_candidates | select_present_files | wc -l | tr -d ' ')"
fi

# --- verdict cache: closures, keys, cache dir --------------------------------

CACHE_FIXTURE="$FIXTURE_DIR/cache"
mkdir -p "$CACHE_FIXTURE/scripts/lib"
(
	cd "$CACHE_FIXTURE"
	cat >scripts/a.sh <<'SH'
# shellcheck source=scripts/lib/x.sh
source "$R/x.sh"
SH
	cat >scripts/lib/x.sh <<'SH'
# shellcheck disable=SC1090 source=scripts/lib/y.sh
source "$R/y.sh"
SH
	printf 'y=1\n' >scripts/lib/y.sh
	cat >scripts/b.sh <<'SH'
# shellcheck source=/dev/null
source "$Q"
# shellcheck source=scripts/not-a-candidate.sh
SH
	printf 'echo\n' >scripts/not-a-candidate.sh

	expect closure-transitive $'scripts/a.sh\tscripts/a.sh scripts/lib/x.sh scripts/lib/y.sh' \
		"$(source_closures scripts/a.sh scripts/lib/x.sh scripts/lib/y.sh scripts/b.sh | head -1)"
	expect closure-non-candidates $'scripts/b.sh\tscripts/b.sh' \
		"$(source_closures scripts/a.sh scripts/lib/x.sh scripts/lib/y.sh scripts/b.sh | tail -1)"
	printf '  . "scripts/lib/y.sh"\nsource scripts/b.sh; echo\n' >scripts/literal.sh
	: >scripts/empty.sh
	expect closure-literal-paths $'scripts/literal.sh\tscripts/literal.sh scripts/lib/y.sh scripts/b.sh\nscripts/empty.sh\tscripts/empty.sh' \
		"$(source_closures scripts/literal.sh scripts/empty.sh scripts/lib/y.sh scripts/b.sh | head -2)"

	set_files=(scripts/a.sh scripts/lib/x.sh scripts/lib/y.sh scripts/b.sh)
	before="$(verdict_keys v1 "${set_files[@]}")"
	expect keys-one-per-file 4 "$(cut -f1 <<<"$before" | sort -u | wc -l | tr -d ' ')"
	printf 'y=2\n' >scripts/lib/y.sh
	after="$(verdict_keys v1 "${set_files[@]}")"
	# A change two hops down re-keys every script that reaches it and nothing else.
	expect keys-follow-closure 'scripts/a.sh scripts/lib/x.sh scripts/lib/y.sh' \
		"$(join -t $'\t' -1 2 -2 2 <(sort -t $'\t' -k2 <<<"$before") <(sort -t $'\t' -k2 <<<"$after") |
			awk -F'\t' '$2 != $3 { print $1 }' | paste -sd ' ' -)"
	expect keys-cover-version '' \
		"$(comm -12 <(cut -f1 <<<"$after" | sort) <(verdict_keys v2 "${set_files[@]}" | cut -f1 | sort))"
)

expect cache-off-on-ci '' "$(CI=true SHELLCHECK_CACHE_DIR=/x verdict_cache_dir)"
expect cache-off-by-flag '' "$(CI='' SHELLCHECK_CACHE=off SHELLCHECK_CACHE_DIR=/x verdict_cache_dir)"
expect cache-dir-override /x "$(CI='' SHELLCHECK_CACHE='' SHELLCHECK_CACHE_DIR=/x verdict_cache_dir)"

# --- verdict cache end to end, with the real shellcheck ----------------------

# summary DIR — run the gate in fixture repo DIR; print its exit status and its
# "N of M" count, which says how many scripts it actually linted.
summary() {
	local out rc=0
	out="$(cd "$1" && CI='' SHELLCHECK_CACHE='' SHELLCHECK_CACHE_DIR="$1.cache" \
		bash scripts/ci/shellcheck-scripts.sh 2>&1)" || rc=$?
	printf 'rc=%s %s\n' "$rc" "$(sed -n 's/^==> shellcheck \([0-9]* of [0-9]*\).*/\1/p' <<<"$out")"
}

E2E="$FIXTURE_DIR/e2e"
mkdir -p "$E2E/scripts/lib" "$E2E/scripts/ci"
cp "$REPO_ROOT/scripts/lib/common.sh" "$E2E/scripts/lib/"
cp "$REPO_ROOT/scripts/ci/shellcheck-scripts.sh" "$E2E/scripts/ci/"
(
	cd "$E2E"
	git init -q -b main .
	git config maintenance.auto false
	cat >scripts/uses.sh <<'SH'
#!/usr/bin/env bash
# shellcheck source=scripts/lib/defs.sh
source "$0.d/defs.sh"
echo "$shared"
SH
	printf '#!/usr/bin/env bash\n# shellcheck disable=SC2034\nshared=1\n' >scripts/lib/defs.sh
	printf '#!/usr/bin/env bash\necho ok\n' >scripts/plain.sh
)
expect e2e-cold 'rc=0 5 of 5' "$(summary "$E2E")"
expect e2e-warm 'rc=0 0 of 5' "$(summary "$E2E")"
# Dropping the definition breaks uses.sh through its closure, so both re-run.
printf '#!/usr/bin/env bash\n' >"$E2E/scripts/lib/defs.sh"
expect e2e-dep-change-fails 'rc=1 2 of 5' "$(summary "$E2E")"
expect e2e-failure-not-cached 'rc=1 2 of 5' "$(summary "$E2E")"
printf '#!/usr/bin/env bash\n# shellcheck disable=SC2034\nshared=2\n' >"$E2E/scripts/lib/defs.sh"
expect e2e-fixed 'rc=0 2 of 5' "$(summary "$E2E")"
rm -rf "$E2E.cache"

if (( fails > 0 )); then
	echo "shellcheck-scripts-test: $fails failure(s)" >&2
	exit 1
fi
echo "shellcheck-scripts-test: all assertions passed"
