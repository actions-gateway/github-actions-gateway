#!/usr/bin/env bash
# wait-for-run-test.sh — assertions for wait-for-run.sh against a scripted `gh`
# and a no-op `sleep`. A run that did not succeed, or was never read, must not
# exit 0.
set -euo pipefail
shopt -s inherit_errexit

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
fail=0

# Each call prints the next line of $WORK/replies, repeating the last; ERR fails.
cat >"$WORK/gh" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >>"$STUB_DIR/calls"
n="$(wc -l <"$STUB_DIR/calls")"
total="$(wc -l <"$STUB_DIR/replies")"
reply="$(awk -v n="$((n < total ? n : total))" 'NR == n' "$STUB_DIR/replies")"
[[ "$reply" != ERR ]] || { echo "HTTP 502" >&2; exit 1; }
printf '%s\n' "$reply"
STUB
printf '#!/usr/bin/env bash\n' >"$WORK/sleep"
chmod +x "$WORK/gh" "$WORK/sleep"

# expect NAME WANT_EXIT WANT_READS REPLIES ARG...
expect() {
	local name="$1" want="$2" reads="$3" got=0 made
	printf '%b\n' "$4" >"$WORK/replies"
	shift 4
	: >"$WORK/calls"
	STUB_DIR="$WORK" PATH="$WORK:$PATH" "$SCRIPT_DIR/wait-for-run.sh" "$@" >"$WORK/out" 2>&1 || got=$?
	made="$(wc -l <"$WORK/calls" | tr -d ' ')"
	if [[ "$got" == "$want" && "$made" == "$reads" ]]; then
		printf '[wait-for-run-test] ok   %s\n' "$name"
	else
		printf '[wait-for-run-test] FAIL %s: exit %s after %s read(s), want %s after %s\n' \
			"$name" "$got" "$made" "$want" "$reads" >&2
		cat "$WORK/out" >&2
		fail=1
	fi
}

expect "success is 0" 0 1 'completed success' 7
expect "it waits for a running run" 0 3 'queued \nin_progress \ncompleted success' 7
expect "failure is 1" 1 1 'completed failure' 7
expect "cancelled is 1" 1 1 'completed cancelled' 7
expect "five failed reads in a row stop it" 2 5 'ERR' 7
expect "a read that recovers resets the count" 0 10 'ERR\nERR\nERR\nERR\nin_progress \nERR\nERR\nERR\nERR\ncompleted success' 7
expect "a run that never finishes stops at the limit" 2 5 'in_progress ' 7 120
expect "a missing run id is a usage error" 2 0 'completed success'
expect "a run id that is not a number is a usage error" 2 0 'completed success' abc

exit "$fail"
