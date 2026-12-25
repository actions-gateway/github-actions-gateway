#!/usr/bin/env bash
# check-gates-green-test.sh — pins the classification the gate check turns on.
#
# The skip direction is asserted as hard as the pass direction: a run whose
# heavy job was path-skipped still concludes `success`, and a classifier that
# only ever answered "ok" would call that commit validated.
#
# The pure helpers are sourced rather than driven through the network, so the suite
# stays offline and deterministic under `make scripts-test`.
set -euo pipefail
shopt -s inherit_errexit

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SUBJECT="$SCRIPT_DIR/check-gates-green.sh"

pass=0
fail=0
ok() {
	printf '[check-gates-green-test] ok   %s\n' "$1"
	pass=$((pass + 1))
}
bad() {
	printf '[check-gates-green-test] FAIL %s\n' "$1" >&2
	fail=$((fail + 1))
}

expect() {
	local desc="$1" want="$2" got="$3"
	if [[ "$got" == "$want" ]]; then
		ok "$desc"
	else
		bad "$desc"
		printf '       want: %s\n       got:  %s\n' "$want" "$got" >&2
	fi
}

# Usage errors are exit 2, distinct from a real finding, so a broken invocation
# cannot be read as "the gates are red".
rc=0
"$SUBJECT" a b >/dev/null 2>&1 || rc=$?
expect "too many arguments is a usage error" 2 "$rc"

rc=0
"$SUBJECT" definitely-not-a-ref >/dev/null 2>&1 || rc=$?
expect "a ref that is not a commit is exit 2" 2 "$rc"

# Not followed by shellcheck: the library guard returns early, so following it
# makes every case below look unreachable (SC2317) when they all run.
# shellcheck source=/dev/null
CHECK_GATES_GREEN_LIB=1 source "$SUBJECT"

# --- skipped_jobs: the direction that matters -------------------------------
#
# This fixture is the real shape measured on 050f1e80e: `changes` and the always()
# gate job succeed while the heavy job is skipped, and the run concludes success.
run_with_skip='{"jobs":[
	{"name":"changes","conclusion":"success"},
	{"name":"e2e-gate","conclusion":"success"},
	{"name":"e2e","conclusion":"skipped"}]}'
expect "a path-skipped heavy job is reported, not swallowed" \
	"e2e" "$(skipped_jobs "$run_with_skip")"

run_full='{"jobs":[
	{"name":"changes","conclusion":"success"},
	{"name":"e2e-gate","conclusion":"success"},
	{"name":"e2e","conclusion":"success"}]}'
expect "a run that executed in full reports no skips" \
	"" "$(skipped_jobs "$run_full")"

multi='{"jobs":[
	{"name":"promql","conclusion":"skipped"},
	{"name":"validate","conclusion":"skipped"}]}'
expect "every skipped job is named" \
	"promql, validate" "$(skipped_jobs "$multi")"

# --- successful_runs: any lane may answer, and all are offered --------------
#
# The merge queue is where a commit is validated, so a merge_group success counts
# even when the push lane for the same SHA is still pending.
runs_queue='[{"event":"push","status":"queued","conclusion":null,"databaseId":1},
	{"event":"merge_group","status":"completed","conclusion":"success","databaseId":2}]'
expect "a merge_group success answers for the commit" \
	"merge_group	2" "$(successful_runs "$runs_queue")"

# Both lanes are handed back, because they disagree about what they execute: a
# merge_group run path-gates its heavy job where the push lane runs it outright.
# Returning only the newest would make the verdict depend on list order.
runs_both='[{"event":"push","status":"completed","conclusion":"success","databaseId":9},
	{"event":"merge_group","status":"completed","conclusion":"success","databaseId":8}]'
expect "every successful lane is offered, not just the newest" \
	"push	9
merge_group	8" "$(successful_runs "$runs_both")"

runs_red='[{"event":"merge_group","status":"completed","conclusion":"failure","databaseId":3}]'
expect "a failed lane is not offered" "" "$(successful_runs "$runs_red")"
expect "a failing lane is described, not just counted" \
	"merge_group:completed/failure" "$(run_state "$runs_red")"
expect "an empty lane list says so" \
	"no run found for this commit" "$(run_state '[]')"

# --- workflow_for: the derivation, and its fail-safe ------------------------
expect "a gate context resolves to the workflow declaring it" \
	"e2e-calico.yml" "$(workflow_for e2e-calico-gate)"

# The case that killed the obvious implementation: a context whose stem is not its
# filename. Deriving `<name>-gate` -> `<name>.yml` sends this to `e2e.yml`, which
# does not exist, and the e2e lane silently leaves the pre-flight.
expect "a context whose stem is not its filename still resolves" \
	"e2e-test.yml" "$(workflow_for e2e-gate)"

expect "a context no workflow declares maps to nothing" \
	"" "$(workflow_for no-such-thing-gate)"

# The derivation is only worth anything if it still matches the repository. Every
# context the ruleset requires must resolve, or the pre-flight under-covers exactly
# the way it did when e2e-calico was absent from a hand-kept list.
ctxs="$(required_contexts || true)"
if [[ -n "$ctxs" ]]; then
	bad_ctx=""
	while IFS= read -r c; do
		[[ -n "$c" ]] || continue
		[[ -n "$(workflow_for "$c")" ]] || bad_ctx+="${c} "
	done <<<"$ctxs"
	expect "every required context resolves to a workflow" "" "${bad_ctx% }"
else
	printf '[check-gates-green-test] SKIP ruleset case (rulesets unreadable — offline or no permission)\n'
fi

# --- failed reads: never a pass, and never a red gate ------------------------
#
# The stub answers each call from $STUB: `<name>` holds the body, `<name>.rc` the
# status. It prints the body raw when it fails, as `gh api --jq` does.
STUB="$(mktemp -d)"
export STUB
trap 'rm -rf "${STUB:?}"' EXIT
mkdir "$STUB/bin"
cat >"$STUB/bin/gh" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
jq_expr="."
args=("$@")
for ((i = 0; i < $#; i++)); do
	[[ "${args[i]}" != --jq ]] || jq_expr="${args[i + 1]}"
done
case "$1 $2" in
"api "*/rulesets) name=rulesets ;;
"api "*/rulesets/*) name="ruleset-${2##*/}" ;;
"api "*/jobs?per_page=100) name="${2%/jobs*}" && name="jobs-${name##*/}" ;;
"run list") name=runs ;;
*) echo "stub gh: unexpected call: $*" >&2; exit 99 ;;
esac
if [[ ! -f "$STUB/$name" ]]; then
	echo '{"message":"Not Found","status":"404"}'
	exit 1
fi
rc="$(<"$STUB/$name.rc")"
if ((rc != 0)); then
	cat "$STUB/$name"
	exit "$rc"
fi
jq -r "$jq_expr" "$STUB/$name"
EOF
chmod +x "$STUB/bin/gh"

ERROR_BODY='{"message":"API rate limit exceeded","status":"403"}'
# answer NAME BODY [RC]
answer() {
	printf '%s' "$2" >"$STUB/$1"
	printf '%s' "${3:-0}" >"$STUB/$1.rc"
}
stubbed() { PATH="$STUB/bin:$PATH" "$@"; }

# Two rulesets naming one gate each, and one full push lane answering for both.
healthy() {
	answer rulesets '[{"id":1},{"id":2}]'
	answer ruleset-1 '{"rules":[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"e2e-gate"}]}}]}'
	answer ruleset-2 '{"rules":[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"e2e-calico-gate"}]}}]}'
	answer runs '[{"event":"push","status":"completed","conclusion":"success","databaseId":9},
		{"event":"merge_group","status":"completed","conclusion":"success","databaseId":8}]'
	answer jobs-9 "$run_full"
	answer jobs-8 "$run_with_skip"
}

# verdict DESC WANT_RC WANT_TEXT — run the check against the stub's current answers.
verdict() {
	local rc=0 out
	out="$(stubbed "$SUBJECT" HEAD 2>&1)" || rc=$?
	expect "$1: exit" "$2" "$rc"
	if [[ "$out" == *"$3"* ]]; then
		ok "$1: says so"
	else
		bad "$1: output lacks '$3'"
		printf '%s\n' "$out" >&2
	fi
}

healthy
expect "every ruleset's contexts are read" "e2e-calico-gate
e2e-gate" "$(stubbed required_contexts)"
verdict "a commit whose gates ran in full passes" 0 "all 2 gate(s) ran and passed"

answer rulesets "$ERROR_BODY" 1
expect "a ruleset error body is not read as contexts" "" "$(stubbed required_contexts)"
# Every lane answers in full here, so only the ruleset read can decide the verdict.
answer jobs-8 "$run_full"
verdict "an unreadable ruleset list is unmeasured" 2 "UNMEASURED — no required checks"
answer rulesets '[]'
verdict "a repository with no ruleset is unmeasured" 2 "UNMEASURED — no required checks"

healthy
answer ruleset-2 "$ERROR_BODY" 1
expect "one unread ruleset voids the list" "" "$(stubbed required_contexts)"
answer ruleset-2 "" 1
expect "one bodiless ruleset failure voids the list" "" "$(stubbed required_contexts)"
answer jobs-8 "$run_full"
verdict "one unread ruleset is unmeasured" 2 "UNMEASURED — no required checks"
answer ruleset-1 '{"rules":[{"type":"deletion"}]}'
answer ruleset-2 '{"rules":[{"type":"deletion"}]}'
verdict "rulesets requiring no check are unmeasured" 2 "UNMEASURED — no required checks"

healthy
answer runs "" 1
verdict "a failed run list is unmeasured" 2 "UNMEASURED — gh run list failed"

healthy
answer runs '[{"event":"push","status":"completed","conclusion":"success","databaseId":9}]'
answer jobs-9 "" 1
verdict "a job read with no body is unmeasured" 2 "UNMEASURED — no job list for push run 9"
answer jobs-9 "$ERROR_BODY" 1
verdict "a job read with an error body is unmeasured" 2 "UNMEASURED — no job list for push run 9"
answer jobs-9 '{"total_count":0,"jobs":[]}'
verdict "a run listing no jobs is unmeasured" 2 "UNMEASURED — no job list for push run 9"

healthy
answer jobs-9 "" 1
verdict "an unread lane outranks a skipped one" 2 "UNMEASURED — no job list for push run 9"
answer jobs-8 "$run_full"
verdict "a full lane answers despite an unread one" 0 "ok (merge_group)"

healthy
answer jobs-9 "$run_with_skip"
verdict "a commit whose lanes all skipped is a finding" 1 "SKIPPED"

printf '[check-gates-green-test] %d passed, %d failed\n' "$pass" "$fail"
[[ "$fail" -eq 0 ]]
