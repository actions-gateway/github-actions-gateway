#!/usr/bin/env bash
#
# Unit tests for scripts/updatecli/dry-run.sh: what it hands updatecli keeps
# every source and target and holds nothing that can push or open a PR. A stub
# stands in for updatecli.
#
# Runs under `make check` (via `make scripts-test`) and the CI scripts-test job.
set -euo pipefail
shopt -s inherit_errexit

cd "$(git rev-parse --show-toplevel)"

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT INT TERM

fails=0
# check NAME COMMAND... — pass when COMMAND succeeds.
check() {
	local name="$1"
	shift
	if "$@"; then
		printf 'ok   %s\n' "$name"
	else
		printf 'FAIL %s\n' "$name" >&2
		fails=$((fails + 1))
	fi
}

# count PATTERN DIR — the lines matching PATTERN across DIR's manifests.
count() {
	cat "$2"/*.yaml | awk -v p="$1" '$0 ~ p { n++ } END { print n + 0 }'
}

mkdir -p "$WORK/bin" "$WORK/empty"
cat >"$WORK/bin/updatecli" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$1 $2" >"$STUB_OUT/args"
cp "$3"/*.yaml "$STUB_OUT/"
exit "${STUB_STATUS:-0}"
EOF
chmod +x "$WORK/bin/updatecli"
mkdir "$WORK/seen"

STUB_OUT="$WORK/seen" PATH="$WORK/bin:$PATH" scripts/updatecli/dry-run.sh
check 'runs diff, never apply' test "$(cat "$WORK/seen/args")" = 'diff --config'

scm='^scms:|^actions:|scmid:|github/pullrequest'
check 'the manifests carry scm lines to strip' test "$(count "$scm" updatecli.d)" -gt 0
check 'no scm line survives' test "$(count "$scm" "$WORK/seen")" -eq 0
for kept in '^sources:' '^targets:' '^    kind: ' '^      matchpattern: '; do
	want="$(awk '/^[^[:space:]#]/ { d = ($1 == "scms:" || $1 == "actions:") } !d' updatecli.d/*.yaml |
		awk -v p="$kept" '$0 ~ p { n++ } END { print n + 0 }')"
	check "every '$kept' line survives ($want)" test "$(count "$kept" "$WORK/seen")" -eq "$want"
done

status=0
STUB_STATUS=3 STUB_OUT="$WORK/seen" PATH="$WORK/bin:$PATH" \
	scripts/updatecli/dry-run.sh updatecli.d/kind.yaml || status=$?
check "updatecli's failure is the script's" test "$status" -eq 3

scripts/updatecli/dry-run.sh --render-only "$WORK/one" updatecli.d/kind.yaml
check '--render-only writes the named manifest alone' test "$(ls "$WORK/one")" = kind.yaml

if ((fails)); then
	printf '\n%d test(s) failed\n' "$fails" >&2
	exit 1
fi
printf '\nall updatecli dry-run tests passed\n'
