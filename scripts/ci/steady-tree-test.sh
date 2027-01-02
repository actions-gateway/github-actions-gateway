#!/usr/bin/env bash
# steady-tree-test.sh — drives steady-tree.sh in throwaway repos, changing the
# tree from inside the wrapped command. Runs under `make scripts-test`.
set -euo pipefail
shopt -s inherit_errexit

SUBJECT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/steady-tree.sh"
WORK="$(mktemp -d)"
trap 'rm -rf "${WORK}"' EXIT
REPO="${WORK}/repo"
pass=0
fail=0

fixture() {
	rm -rf "${REPO}"
	mkdir -p "${REPO}/sub"
	cd "${REPO}"
	git init -q
	git config maintenance.auto false
	git config gc.auto 0
	git config user.name t
	git config user.email t@example.com
	echo ignored/ >.gitignore
	echo one >tracked
	git add -A
	git commit -q -m one
}

# expect NAME WANT_RC WANT_TEXT COMMAND — run COMMAND under the subject in the
# fixture. An empty WANT_TEXT requires silence.
expect() {
	local name="$1" want_rc="$2" want="$3" rc=0 out
	out="$("${SUBJECT}" bash -c "$4" 2>&1)" || rc=$?
	if ((rc == want_rc)) && { [[ -n "${want}" && "${out}" == *"${want}"* ]] || [[ -z "${want}" && -z "${out}" ]]; }; then
		printf '[steady-tree-test] ok   %s\n' "${name}"
		pass=$((pass + 1))
	else
		printf '[steady-tree-test] FAIL %s (rc=%s, want %s): %s\n' "${name}" "${rc}" "${want_rc}" "${out}" >&2
		fail=$((fail + 1))
	fi
}

fixture
expect "a still tree passes silently" 0 "" true
expect "a failure keeps its status" 7 "" "exit 7"
expect "an ignored file does not count" 0 "" "mkdir -p ignored && echo x >ignored/log"
expect "a file written and restored does not count" 0 "" "echo two >tracked; echo one >tracked"
expect "an edit fails a pass and names the file" 1 "changed: tracked" "echo two >tracked"
expect "a failure on a changed tree keeps its status" 7 "It failed (exit 7)" "echo three >tracked; exit 7"

fixture
echo dirty >tracked
echo new >untracked
expect "files already changed before the run do not count" 0 "" true
expect "an edit to an untracked file counts" 1 "changed: untracked" "echo newer >untracked"
expect "an added file counts" 1 "changed: added" "echo x >added"
expect "a deleted file counts" 1 "changed: tracked" "rm tracked"

fixture
echo staged >tracked
git add tracked
before="$(git diff --cached)"
expect "a commit moves HEAD with no file changed" 1 "HEAD moved" "git commit -q -m two"
git reset -q --soft HEAD^
expect "the caller's staged change survives a run" 0 "" true
if [[ "$(git diff --cached)" == "${before}" && -z "$(git diff)" ]]; then
	printf '[steady-tree-test] ok   the index is untouched\n'
	pass=$((pass + 1))
else
	printf '[steady-tree-test] FAIL the index is untouched\n' >&2
	fail=$((fail + 1))
fi

# The file and the index carry one old mtime, the state a file staged and edited
# within a second is in.
fixture
git config core.trustctime false
echo aaa >tracked
touch -t 202001010000 tracked
git add tracked
touch -t 202001010000 .git/index
expect "a same-size edit with an unchanged mtime counts" 1 "changed: tracked" \
	"echo bbb >tracked; touch -t 202001010000 tracked"

# A required filter that fails stops git adding the file, whatever the uid.
fixture
git config filter.broken.clean false
git config filter.broken.required true
echo 'unaddable filter=broken' >.gitattributes
echo x >unaddable
expect "a file git cannot add refuses before running" 2 "could not read" "echo two >tracked"
rm unaddable
expect "a file git cannot add, left by the run, is refused" 2 "could not read" "echo x >unaddable"

fixture
cd sub
expect "a run from a subdirectory sees the whole tree" 1 "changed: tracked" "echo two >../tracked"

mkdir "${WORK}/bare"
cd "${WORK}/bare"
expect "outside a repository it refuses before running" 2 "could not read" "echo ran"

printf '[steady-tree-test] %d passed, %d failed\n' "${pass}" "${fail}"
((fail == 0))
