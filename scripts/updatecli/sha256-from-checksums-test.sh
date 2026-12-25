#!/usr/bin/env bash
#
# Unit tests for scripts/updatecli/sha256-from-checksums.sh: it prints exactly
# the asset's digest, and a file that does not settle the digest fails with an
# empty stdout, since updatecli would write whatever was printed into a pin.
# Fixtures are read over file://, so there is no network.
# Runs under `make check` (via `make scripts-test`) and the CI scripts job.
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
cd "$REPO_ROOT"
SCRIPT="$REPO_ROOT/scripts/updatecli/sha256-from-checksums.sh"
WORK="$REPO_ROOT/tmp/sha256-from-checksums-test.$$"
mkdir -p "$WORK"
trap 'rm -rf "$WORK"' EXIT INT TERM

fails=0
A="$(printf 'a%.0s' {1..64})"
B="$(printf 'b%.0s' {1..64})"

# expect NAME WANT_RC WANT_STDOUT ASSET - run against $WORK/sums.
expect() {
	local name="$1" want_rc="$2" want="$3" asset="$4" rc=0
	"$SCRIPT" "file://$WORK/sums" "$asset" >"$WORK/out" 2>"$WORK/err" || rc=$?
	# Compared as files: a command substitution would hide a trailing newline.
	printf '%s' "$want" >"$WORK/want"
	if ((rc == want_rc)) && cmp -s "$WORK/out" "$WORK/want"; then
		printf 'ok   %s\n' "$name"
	else
		printf 'FAIL %s: rc=%d want %d, stdout=[%s]\n' "$name" "$rc" "$want_rc" "$(<"$WORK/out")" >&2
		fails=$((fails + 1))
	fi
}

printf '%s  tool-linux-arm64.tgz\n%s  tool-linux-amd64.tgz\n' "$A" "$B" >"$WORK/sums"
expect 'the named asset, no trailing newline' 0 "$B" tool-linux-amd64.tgz
expect 'an asset the file does not list' 1 '' tool-linux-riscv.tgz
expect 'a name that is only a prefix' 1 '' tool-linux-amd64

printf '%s *tool.tgz\n' "$A" >"$WORK/sums"
expect 'a binary-mode marker' 0 "$A" tool.tgz

printf '%s  tool.tgz\n%s  tool.tgz\n' "$A" "$B" >"$WORK/sums"
expect 'an asset listed twice' 1 '' tool.tgz

printf 'not-a-digest  tool.tgz\n' >"$WORK/sums"
expect 'a line that carries no sha256' 1 '' tool.tgz

if ((fails)); then
	printf '\n%d test(s) failed\n' "$fails" >&2
	exit 1
fi
printf '\nall sha256-from-checksums tests passed\n'
