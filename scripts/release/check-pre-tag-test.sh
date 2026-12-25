#!/usr/bin/env bash
# check-pre-tag-test.sh — assertions for check-pre-tag.sh in a throwaway repo,
# with the delegated checks stubbed; each has a suite of its own.
set -euo pipefail
shopt -s inherit_errexit

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SUBJECT="$SCRIPT_DIR/check-pre-tag.sh"
# shellcheck source=scripts/lib/common.sh
source "$SCRIPT_DIR/../lib/common.sh"

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
REPO="$WORK/repo"
STUBS="$WORK/stubs"
fail=0

mkdir -p "$STUBS/release" "$STUBS/docs" "$REPO/docs/operations"
for check in release/check-candidate-covers-main release/check-vuln-policy docs/check-release-pins docs/check-roadmap; do
	cat >"$STUBS/$check.sh" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
name="$(basename "$0" .sh)"
printf '%s ref=%s tag=%s\n' "$name" "${1:-}" "${GAG_RELEASE_TAG:-}" >"$STUB_LOG/$name"
[[ "${STUB_FAIL:-}" != "$name" ]]
STUB
	chmod +x "$STUBS/$check.sh"
done

git init -q -b main "$REPO"
git -C "$REPO" config user.email t@example.com
git -C "$REPO" config user.name t
git -C "$REPO" config commit.gpgsign false
git -C "$REPO" config maintenance.auto false
for page in README.md docs/index.md docs/oom-reporter.md docs/operations/{gitops,install,upgrade}.md; do
	echo 'image.digest=sha256:<gmc>' >"$REPO/$page"
done
git -C "$REPO" add README.md docs
git -C "$REPO" commit -qm base
git -C "$REPO" tag v1.2.0-rc.1

# expect NAME WANT_EXIT WANT_TEXT ARG... — run the subject in the fixture.
expect() {
	local name="$1" want="$2" text="$3" got=0
	shift 3
	rm -rf "$WORK/log"
	mkdir "$WORK/log"
	(cd "$REPO" && STUB_LOG="$WORK/log" CHECK_PRE_TAG_SCRIPTS="$STUBS" RUN_PARALLEL_HISTORY=off \
		"$SUBJECT" "$@") >"$WORK/out" 2>&1 || got=$?
	die_if_killed "$name" "$got"
	if [[ "$got" == "$want" ]] && grep -qF -- "$text" "$WORK/out"; then
		printf '[check-pre-tag-test] ok   %s\n' "$name"
	else
		printf '[check-pre-tag-test] FAIL %s: exit %s, want %s with "%s"\n' "$name" "$got" "$want" "$text" >&2
		cat "$WORK/out" >&2
		fail=1
	fi
}

expect "a clean tree may be tagged" 0 "v1.2.0 may be tagged" v1.2.0 main
for name in check-candidate-covers-main check-vuln-policy check-release-pins check-roadmap; do
	if ! grep -q "tag=v1.2.0" "$WORK/log/$name"; then
		echo "[check-pre-tag-test] FAIL $name did not run with the tag simulated" >&2
		fail=1
	fi
done
for name in check-candidate-covers-main check-vuln-policy; do
	if ! grep -q "ref=main " "$WORK/log/$name"; then
		echo "[check-pre-tag-test] FAIL $name was not given the ref" >&2
		fail=1
	fi
done

for name in check-candidate-covers-main check-vuln-policy check-release-pins check-roadmap; do
	STUB_FAIL="$name" expect "$name failing blocks the tag" 1 "do not tag v1.2.0" v1.2.0 main
done

expect "a prerelease is refused" 2 "usage:" v1.2.0-rc.1 main
expect "an unknown ref measures nothing" 2 "not a commit" v1.2.0 nope
expect "a version with no candidate measures nothing" 2 "no candidate of v1.3.0" v1.3.0 main

echo 'edited' >>"$REPO/README.md"
expect "a checkout that differs measures nothing" 2 "differs from main" v1.2.0 main

printf 'image.digest=sha256:%064d\n' 0 >"$REPO/docs/operations/install.md"
git -C "$REPO" commit -qam "a digest left behind"
expect "a digest left in an install page blocks the tag" 1 "docs/operations/install.md:1:" v1.2.0 main

git -C "$REPO" tag v1.2.0
expect "an existing tag measures nothing" 2 "already tagged" v1.2.0 main

exit "$fail"
