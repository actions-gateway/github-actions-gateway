#!/usr/bin/env bash
#
# Unit tests for scripts/lib/bounded.sh, for scripts/fetch/retry.sh applying it
# to each attempt, and for the one caller that raises that bound. Runs under `make check` (via `make scripts-test`).
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
# shellcheck source=scripts/lib/bounded.sh
source "$REPO_ROOT/scripts/lib/bounded.sh"

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

fails=0
expect() {
	local name="$1" want="$2" got="$3"
	if [[ "$got" == "$want" ]]; then
		printf 'ok   %s\n' "$name"
	else
		printf 'FAIL %s: want %s got %s\n' "$name" "$want" "$got" >&2
		fails=$((fails + 1))
	fi
}

# hang: ignores TERM and waits on a child, whose PID it records.
cat >"$WORK/hang" <<'STUB'
#!/usr/bin/env bash
trap '' TERM
sleep 120 &
echo "$!" >"$1"
wait
STUB
chmod +x "$WORK/hang"

# SIGKILL lands after kill(2) returns, and a zombie still answers kill -0.
alive() {
	for _ in {1..50}; do
		[[ "$(ps -o stat= -p "$1" || true)" =~ ^[^Z] ]] || {
			echo no
			return
		}
		sleep 0.1
	done
	echo yes
}

rc=0
run_bounded 30 bash -c 'exit 7' || rc=$?
expect "a command's own status is returned" 7 "$rc"

# The script's own stdin: a pipe to run_bounded itself would reach the command
# with or without the redirect under test.
echo hello >"$WORK/in"
expect "the command keeps the caller's stdin" hello \
	"$(bash -c 'source "$1"; run_bounded 30 cat' _ "$REPO_ROOT/scripts/lib/bounded.sh" <"$WORK/in")"

rc=0
started=$SECONDS
run_bounded 1 "$WORK/hang" "$WORK/child" 2>"$WORK/err" || rc=$?
expect 'a hung command returns 124' 124 "$rc"
expect 'it is cut off at the bound' yes "$( ((SECONDS - started < 60)) && echo yes || echo no)"
expect 'its child is killed too' no "$(alive "$(<"$WORK/child")")"
expect 'the timeout is reported' yes "$(grep -q 'timed out after 1s' "$WORK/err" && echo yes || echo no)"

# The poll must not leave /bin/sleep hashed over a caller's stubbed sleep.
mkdir "$WORK/bin"
printf '#!/usr/bin/env bash\necho stubbed >>"%s"\n' "$WORK/sleeps" >"$WORK/bin/sleep"
chmod +x "$WORK/bin/sleep"
(
	# shellcheck disable=SC2030 # the stub is meant to end with the subshell
	PATH="$WORK/bin:$PATH"
	hash -r
	run_bounded 30 bash -c 'command -p sleep 1'
	sleep 9
)
expect "a caller's stubbed sleep is still the one it gets" stubbed "$(cat "$WORK/sleeps" 2>/dev/null || echo real)"

# A signal to the caller reaches the command, then the caller's own trap.
rm -f "$WORK/child"
cat >"$WORK/caller" <<STUB
#!/usr/bin/env bash
set -euo pipefail
source "$REPO_ROOT/scripts/lib/bounded.sh"
trap 'echo trapped >"$WORK/trapped"; exit 143' TERM
run_bounded 30 "$WORK/hang" "$WORK/child"
STUB
bash "$WORK/caller" &
caller=$!
for _ in {1..100}; do
	[[ -s "$WORK/child" ]] && break
	sleep 0.1
done
kill -TERM "$caller"
rc=0
wait "$caller" || rc=$?
expect "TERM runs the caller's own trap" 143 "$rc"
expect "the caller's trap ran" trapped "$(cat "$WORK/trapped" 2>/dev/null || echo missing)"
expect 'TERM kills the bounded command' no "$(alive "$(<"$WORK/child")")"

# --- fetch/retry.sh ----------------------------------------------------------

rc=0
RETRY_ATTEMPTS=2 RETRY_DELAY=0 RETRY_ATTEMPT_TIMEOUT=1 \
	"$REPO_ROOT/scripts/fetch/retry.sh" "$WORK/hang" "$WORK/child" >"$WORK/retry.log" 2>&1 || rc=$?
expect 'retry.sh exits 1 when every attempt hangs' 1 "$rc"
expect 'retry.sh bounds each attempt and reaches the retry' 2 "$(grep -c 'timed out after 1s' "$WORK/retry.log" || true)"

# --- security/trivy-scan.sh --------------------------------------------------
#
# Its retried command is an image build, which retry.sh's default would kill.
mkdir "$WORK/scan"
# shellcheck disable=SC2016 # expanded by the stub, not here
printf '#!/usr/bin/env bash\necho "${RETRY_ATTEMPT_TIMEOUT:-unset}" >>"%s"\n' "$WORK/limits" >"$WORK/scan/docker"
printf '#!/usr/bin/env bash\n' >"$WORK/scan/trivy"
chmod +x "$WORK/scan/docker" "$WORK/scan/trivy"
# shellcheck disable=SC2031 # the outer PATH is the one wanted
env -u RETRY_ATTEMPT_TIMEOUT PATH="$WORK/scan:$PATH" TRIVY_IMAGES=gmc \
	"$REPO_ROOT/scripts/security/trivy-scan.sh" >"$WORK/scan.log" 2>&1
expect "trivy-scan.sh gives its image build an hour" 3600 "$(cat "$WORK/limits" 2>/dev/null || echo none)"

if ((fails > 0)); then
	echo "bounded-test: ${fails} assertion(s) failed" >&2
	exit 1
fi
echo 'bounded-test: all assertions passed'
