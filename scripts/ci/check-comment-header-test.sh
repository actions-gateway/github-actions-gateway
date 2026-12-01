#!/usr/bin/env bash
#
# Unit tests for scripts/ci/check-comment-header.sh.
#
# Each case builds a throwaway repo whose origin/main is a base commit holding a
# script with a 40-line header, then changes it on top. Every passing case also
# asserts how many scripts the gate read, since a gate that read none passes too.
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
# shellcheck source=scripts/lib/common.sh
source "$REPO_ROOT/scripts/lib/common.sh"
GATE="$REPO_ROOT/scripts/ci/check-comment-header.sh"

fails=0
workdirs=()
WORK=""

# shellcheck disable=SC2329 # invoked by `trap cleanup EXIT`
cleanup() {
    local d
    for d in "${workdirs[@]}"; do
        rm -rf "$d"
    done
}
trap cleanup EXIT

# hdr N — N header comment lines.
hdr() {
    awk -v n="$1" 'BEGIN { for (i = 1; i <= n; i++) print "# header line " i }'
}

# sh_script N — a shell script with an N-line header.
sh_script() {
    printf '#!/usr/bin/env bash\n'
    hdr "$1"
    printf 'set -euo pipefail\necho body\n'
}

# py_script N — a Python script whose module docstring spans N lines.
py_script() {
    printf '#!/usr/bin/env python3\n"""Line one.\n'
    awk -v n="$1" 'BEGIN { for (i = 2; i < n; i++) print "line " i }'
    printf '"""\nimport sys\n'
}

new_repo() {
    WORK="$(mktemp -d)"
    workdirs+=("$WORK")
    git -C "$WORK" init -q -b main
    git -C "$WORK" config user.email t@example.com
    git -C "$WORK" config user.name Test
    # A detached `git maintenance run --auto` outlives the commit and prunes
    # the fixture under the next command.
    git -C "$WORK" config maintenance.auto false
    sh_script 40 >"$WORK/old.sh"
    git -C "$WORK" add -A
    git -C "$WORK" commit -qm base
    git -C "$WORK" update-ref refs/remotes/origin/main HEAD
}

put() {
    mkdir -p "$WORK/$(dirname "$1")"
    cat >"$WORK/$1"
}

branch_commit() {
    git -C "$WORK" add -A
    git -C "$WORK" commit -qm change
}

# run_gate NAME WANT [ARGS...] — run the gate in the fixture and compare its
# exit status.
run_gate() {
    local name="$1" want="$2" got=0
    shift 2
    (cd "$WORK" && "$GATE" "$@") >"$WORK/gate.out" 2>&1 || got=$?
    die_if_killed "$name" "$got" "$want"
    if [[ "$got" == "$want" ]]; then
        printf 'ok   %s\n' "$name"
        return
    fi
    printf 'FAIL %s: want exit %s, got %s\n' "$name" "$want" "$got"
    awk '{ print "    " $0 }' "$WORK/gate.out"
    fails=$((fails + 1))
}

# expect_out NAME PATTERN — assert the last run's output matched PATTERN.
expect_out() {
    local name="$1" pattern="$2"
    if grep -q -- "$pattern" "$WORK/gate.out"; then
        printf 'ok   %s\n' "$name"
        return
    fi
    printf 'FAIL %s: no match for %s in:\n' "$name" "$pattern"
    awk '{ print "    " $0 }' "$WORK/gate.out"
    fails=$((fails + 1))
}

# --- the limit, both directions ----------------------------------------------

new_repo
sh_script 31 | put scripts/new.sh
branch_commit
run_gate "an added shell script with a 31-line header fails" 1
expect_out "it names the file and the count" 'scripts/new.sh: header is 31'

new_repo
sh_script 30 | put scripts/new.sh
branch_commit
run_gate "an added shell script with a 30-line header passes" 0
expect_out "it read the script" '1 script(s) read'

new_repo
py_script 31 | put scripts/new.py
branch_commit
run_gate "an added Python script with a 31-line docstring fails" 1
expect_out "it counts the docstring" 'scripts/new.py: header is 31'

new_repo
py_script 30 | put scripts/new.py
branch_commit
run_gate "an added Python script with a 30-line docstring passes" 0
expect_out "it read the script" '1 script(s) read'

new_repo
{ printf '#!/usr/bin/env bash\n# shellcheck shell=bash\n'; hdr 30; printf 'echo body\n'; } | put scripts/new.sh
branch_commit
run_gate "a shellcheck directive is not a header line" 0

new_repo
{ printf '#!/usr/bin/env bash\n'; hdr 15; printf '\n'; hdr 16; printf 'echo body\n'; } | put scripts/new.sh
branch_commit
run_gate "two header blocks split by a blank line are counted together" 1
expect_out "it sums the blocks" 'header is 31'

new_repo
sh_script 31 | put scripts/new.sh
run_gate "an untracked added script is read" 1

new_repo
sh_script 31 | put config/workflow.yaml
branch_commit
run_gate "a YAML file is not a script" 0
expect_out "it read nothing" '0 script(s) read'

# --- what was not added ------------------------------------------------------

new_repo
printf 'echo edited\n' >>"$WORK/old.sh"
branch_commit
run_gate "an edit to an existing script's long header passes" 0
expect_out "it read nothing" '0 script(s) read'

new_repo
git -C "$WORK" mv old.sh moved.sh
branch_commit
run_gate "a renamed long-header script passes" 0
expect_out "it read nothing" '0 script(s) read'

new_repo
cp "$WORK/old.sh" "$WORK/copy.sh"
branch_commit
run_gate "a copy of the same long-header script fails" 1

new_repo
sh_script 40 | put scripts/agent/vendored.sh
printf '# header\nscripts/agent/vendored.sh\tup/vendored.sh\tabc\td1\td1\n' |
    put scripts/ci/vendored-skills.tsv
branch_commit
run_gate "a vendored addition passes" 0
expect_out "it skipped the vendored file" '0 script(s) read'

new_repo
sh_script 40 | put scripts/agent/vendored.sh
printf '# header\nscripts/agent/other.sh\tup/other.sh\tabc\td1\td1\n' |
    put scripts/ci/vendored-skills.tsv
branch_commit
run_gate "an addition the vendored list does not name fails" 1

# --- the base ----------------------------------------------------------------

new_repo
run_gate "a symbolic --base is accepted" 0 --base origin/main
expect_out "and printed as the commit it names" 'since [0-9a-f]\{12\},'

new_repo
git -C "$WORK" update-ref -d refs/remotes/origin/main
run_gate "no origin/main skips by default" 0
expect_out "it says why" 'no merge-base'

new_repo
git -C "$WORK" update-ref -d refs/remotes/origin/main
COMMENT_HEADER_REQUIRE_BASE=1 run_gate "no origin/main fails when a base is required" 2

if ((fails > 0)); then
    printf '\n%d test(s) failed\n' "$fails" >&2
    exit 1
fi
printf '\nall tests passed\n'
