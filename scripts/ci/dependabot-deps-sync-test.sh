#!/usr/bin/env bash
#
# Unit tests for scripts/ci/dependabot-deps-sync.sh: a change under tools/, in a
# commit or only in the working tree, must never reach `make deps-sync`. Also
# checks that Dependabot can update every vendored module it is pointed at.
# `make` is stubbed and each case runs in a throwaway repo.
# Runs under `make check` (via `make scripts-test`) and the CI scripts job.
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
cd "$REPO_ROOT"
SCRIPT="$REPO_ROOT/scripts/ci/dependabot-deps-sync.sh"

WORK="$REPO_ROOT/tmp/dependabot-deps-sync-test.$$"
mkdir -p "$WORK/bin"
trap 'rm -rf "$WORK"' EXIT INT TERM

fails=0

pass() { printf 'ok   %s\n' "$1"; }
fail() {
	printf 'FAIL %s: %s\n' "$1" "$2" >&2
	fails=$((fails + 1))
}

cat >"$WORK/bin/make" <<'STUB'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"$MAKE_CALLS"
STUB
chmod +x "$WORK/bin/make"

repo_git() { git -C "$WORK/repo" -c user.name=t -c user.email=t@example.com "$@"; }

# new_repo - a repo with a `base` branch and HEAD on `bump`, both identical.
new_repo() {
	rm -rf "$WORK/repo"
	mkdir -p "$WORK/repo/tools" "$WORK/repo/api"
	git init -q "$WORK/repo"
	repo_git config maintenance.auto false
	echo v1 >"$WORK/repo/tools/go.mod"
	echo v1 >"$WORK/repo/api/go.mod"
	repo_git add -A
	repo_git commit -q -m base
	repo_git branch base
	repo_git switch -q -c bump
}

# expect NAME WANT - run the script against `base` and compare the make target.
expect() {
	local name="$1" want="$2" rc=0 got
	: >"$WORK/calls"
	(cd "$WORK/repo" && PATH="$WORK/bin:$PATH" MAKE_CALLS="$WORK/calls" "$SCRIPT" base) \
		>"$WORK/out" 2>&1 || rc=$?
	got="$(<"$WORK/calls")"
	if [[ "$rc" == 0 && "$got" == "$want" ]]; then
		pass "$name"
	else
		fail "$name" "want make '$want', got '$got' (rc=$rc)"
	fi
}

new_repo
echo v2 >"$WORK/repo/api/go.mod"
repo_git commit -qam bump
expect 'a runtime bump gets the full sync' deps-sync

new_repo
echo v2 >"$WORK/repo/tools/go.mod"
repo_git commit -qam bump
expect 'a committed tools/ bump is only re-vendored' vendor-sync

new_repo
echo v2 >"$WORK/repo/tools/go.mod"
expect 'an uncommitted tools/ bump is only re-vendored' vendor-sync

# tools/ moving on the base is not this branch's change.
new_repo
repo_git switch -q base
echo v2 >"$WORK/repo/tools/go.mod"
repo_git commit -qam 'tools on base'
repo_git switch -q bump
echo v2 >"$WORK/repo/api/go.mod"
repo_git commit -qam bump
expect 'tools/ moving on the base keeps the full sync' deps-sync

# No job that pushes may call the full sync directly.
for f in .github/workflows/dependabot-go-sync.yml scripts/ci/dependabot-rebase-stale.sh; do
	if grep -nE '^[^#]*make (deps-sync|generate)' "$f" >/dev/null; then
		fail "$f" 'runs make deps-sync or generate itself, past the tools/ check'
	elif ! grep -q '^[^#]*scripts/ci/dependabot-deps-sync.sh' "$f"; then
		fail "$f" 'does not call dependabot-deps-sync.sh'
	else
		pass "$f syncs through dependabot-deps-sync.sh"
	fi
done

# Dependabot runs `go mod vendor` in a module that has vendor/modules.txt, which
# Go refuses under the root go.work. It skips that when go.mod replaces a module
# with a path that does not exist.
checked=0
while read -r dir; do
	[[ -f "$dir/vendor/modules.txt" ]] || continue
	checked=$((checked + 1))
	missing=0
	while read -r path; do
		[[ -n "$path" && ! -e "$dir/$path" ]] && missing=1
	done < <(go mod edit -json "$dir/go.mod" |
		jq -r '.Replace[]?.New | select(.Version == null) | .Path')
	if ((missing)); then
		pass "Dependabot can update $dir/"
	else
		fail "Dependabot can update $dir/" 'its go.mod replaces nothing with a missing path, so every Dependabot update fails'
	fi
done < <(sed -nE 's|^ *(- *)?(directory: *)?"/([a-z][a-zA-Z0-9_/-]*)"$|\3|p' .github/dependabot.yml)
((checked)) || fail 'vendored modules' 'found none in .github/dependabot.yml, so nothing was checked'

if ((fails)); then
	printf '\n%d test(s) failed\n' "$fails" >&2
	exit 1
fi
printf '\nall dependabot-deps-sync tests passed\n'
