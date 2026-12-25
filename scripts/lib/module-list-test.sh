#!/usr/bin/env bash
#
# Every script that loops a Go module list must fail when the list cannot be
# read, rather than loop over nothing and exit 0.
#
# PATH shims break one lister at a time: `go work edit` for workspace_modules,
# `git ls-files '*go.mod'` for the non-workspace listers. The shim also answers
# `go test`, `go vet` and `go mod tidy` with success, so a script that carries on
# regardless reports exit 0 here without doing any heavy work.
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
cd "$REPO_ROOT"
# shellcheck source=scripts/lib/common.sh
source "$REPO_ROOT/scripts/lib/common.sh"

fails=0
WORK="$REPO_ROOT/tmp/module-list-test.$$"
trap 'rm -rf "$WORK"' EXIT INT TERM
mkdir -p "$WORK/bin"

REAL_GO="$(command -v go)"
REAL_GIT="$(command -v git)"

cat >"$WORK/bin/go" <<EOF
#!/usr/bin/env bash
case "\${1:-} \${2:-}" in
	"work edit") [[ "\${BREAK:-}" == workspace ]] && exit 1 ;;
	"mod tidy" | "test "* | "vet "*) exit 0 ;;
esac
exec "$REAL_GO" "\$@"
EOF
cat >"$WORK/bin/git" <<EOF
#!/usr/bin/env bash
if [[ "\${BREAK:-}" == nonworkspace ]]; then
	for arg in "\$@"; do
		[[ "\$arg" == '*go.mod' ]] && exit 1
	done
fi
exec "$REAL_GIT" "\$@"
EOF
chmod +x "$WORK/bin/go" "$WORK/bin/git"

# expect_refusal NAME BREAK LISTER CMD... — CMD, run with BREAK's lister broken,
# exits non-zero and names LISTER as the reason.
expect_refusal() {
	local name="$1" broken="$2" lister="$3" rc=0 out
	shift 3
	out="$(PATH="$WORK/bin:$PATH" BREAK="$broken" GAG_HEAVY_BUILD_LOCK_HELD=1 \
		GOVULNCHECK="$(type -P true)" GOLANGCI_LINT="$(type -P true)" \
		"$@" 2>&1)" || rc=$?
	die_if_killed "$name" "$rc"
	if ((rc != 0)) && [[ "$out" == *"ERROR: $lister failed"* ]]; then
		printf 'ok   %-42s exit=%d\n' "$name" "$rc"
	else
		printf 'FAIL %-42s exit=%d, want non-zero naming %s\n%s\n' \
			"$name" "$rc" "$lister" "$out" >&2
		fails=$((fails + 1))
	fi
}

# sourced SCRIPT CODE — run CODE after sourcing SCRIPT, for a function whose
# script entry point is too heavy to run here or shares state with a real run.
sourced() {
	bash -c "source '$1'; $2"
}

expect_refusal 'go-work-tidy workspace' workspace workspace_modules scripts/go/go-work-tidy.sh
expect_refusal 'go-work-tidy non-workspace' nonworkspace nonworkspace_modules scripts/go/go-work-tidy.sh
expect_refusal 'go-vulncheck workspace' workspace workspace_modules scripts/security/go-vulncheck.sh
expect_refusal 'go-vulncheck non-workspace' nonworkspace firstparty_nonworkspace_modules scripts/security/go-vulncheck.sh
expect_refusal 'go-test workspace' workspace workspace_modules scripts/go/go-test.sh
expect_refusal 'go-test non-workspace' nonworkspace firstparty_nonworkspace_modules scripts/go/go-test.sh
expect_refusal 'go-lint workspace' workspace workspace_modules scripts/go/go-lint.sh
expect_refusal 'go-lint non-workspace' nonworkspace firstparty_nonworkspace_modules scripts/go/go-lint.sh
expect_refusal 'go-vet-tags workspace' workspace workspace_modules scripts/go/go-vet-tags.sh
expect_refusal 'check-path-filters workspace' workspace workspace_modules scripts/ci/check-path-filters.sh

# coverage.sh's entry point sweeps tmp/cover.*, which a real run may be using.
coverage_run="RUN_TMP='$WORK'; run_coverage '$WORK/profile'"
expect_refusal 'coverage workspace' workspace workspace_modules \
	sourced scripts/go/coverage.sh "$coverage_run"
expect_refusal 'coverage non-workspace' nonworkspace firstparty_nonworkspace_modules \
	sourced scripts/go/coverage.sh "$coverage_run"

# validate-throttle.sh's entry point is macOS-only and measures for minutes.
for phase in run_race run_test; do
	expect_refusal "validate-throttle $phase" workspace workspace_modules \
		sourced scripts/agent/validate-throttle.sh "$phase '' 1"
done

# --- capture_modules itself --------------------------------------------------

lists_two() { printf './a\n./b\n'; }
lists_nothing() { :; }
# Output followed by a failure is a truncated list, not a short one.
fails_part_way() {
	printf './a\n'
	return 1
}

# expect_capture NAME LISTER WANT_RC WANT_LIST
expect_capture() {
	local name="$1" lister="$2" want_rc="$3" want="$4" rc=0 got=()
	capture_modules got "$lister" 2>/dev/null || rc=$?
	if ((rc == want_rc)) && [[ "${got[*]}" == "$want" ]]; then
		printf 'ok   %-42s exit=%d\n' "$name" "$rc"
	else
		printf 'FAIL %-42s exit=%d list=[%s]\n' "$name" "$rc" "${got[*]}" >&2
		fails=$((fails + 1))
	fi
}

expect_capture 'capture: two modules' lists_two 0 './a ./b'
expect_capture 'capture: empty list' lists_nothing 1 ''
expect_capture 'capture: partial list then failure' fails_part_way 1 ''

if ((fails > 0)); then
	echo "module-list-test: $fails failure(s)" >&2
	exit 1
fi
echo "module-list-test: all assertions passed"
