#!/usr/bin/env bash
#
# Tests for prepare-restored-cache.sh, against a real Go build cache aged the way
# a restored one is. Each property is asserted without the script first, so a Go
# release that stops needing it shows up here.
#
# Runs under `make scripts-test`.
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
SUBJECT="$REPO_ROOT/scripts/go/prepare-restored-cache.sh"
WORK="$REPO_ROOT/tmp/prepare-restored-cache-test.$$"
trap 'rm -rf "$WORK"' EXIT INT TERM

mkdir -p "$WORK/mod"
cd "$WORK/mod"
export GOCACHE="$WORK/cache" GOWORK=off GOFLAGS=
printf 'module example.test/m\n\ngo 1.27\n' >go.mod
printf 'package m\n\nimport "testing"\n\nfunc TestM(t *testing.T) {}\n' >m_test.go

fails=0
check() {
	local name="$1" want="$2" got="$3"
	if [[ "$got" == "$want" ]]; then
		printf 'ok   %s\n' "$name"
	else
		printf 'FAIL %s: want %s got %s\n' "$name" "$want" "$got" >&2
		fails=$((fails + 1))
	fi
}

# age_cache — date every entry, and the last trim, a week back.
age_cache() {
	local week_ago=$(($(date +%s) - 7 * 86400)) stamp
	stamp="$(date -r "$week_ago" +%Y%m%d%H%M 2>/dev/null || date -d "@$week_ago" +%Y%m%d%H%M)"
	printf '%s' "$week_ago" >"$GOCACHE/trim.txt"
	find "$GOCACHE" -type f -exec touch -t "$stamp" {} +
}

# old_entries — how many entries still carry the aged timestamp.
old_entries() {
	find "$GOCACHE" -type f -name '*-[ad]' -mtime +6 | wc -l | tr -d ' '
}

# replayed — whether `go test` served the result from the cache.
replayed() {
	if [[ "$(go test ./...)" == *'(cached)'* ]]; then echo yes; else echo no; fi
}

go test ./... >/dev/null
check result-replays-without-it yes "$(replayed)"
"$SUBJECT"
check result-runs-again-after-it no "$(replayed)"

age_cache
aged="$(old_entries)"
check fixture-has-old-entries yes "$( ((aged > 0)) && echo yes || echo no)"
"$SUBJECT"
go vet ./...
check old-entries-survive-after-it yes "$( (($(old_entries) > 0)) && echo yes || echo no)"

age_cache
go vet ./...
check old-entries-trimmed-without-it 0 "$(old_entries)"

rm -rf "$GOCACHE"
"$SUBJECT"
check works-on-a-missed-restore yes "$([[ -s "$GOCACHE/trim.txt" ]] && echo yes || echo no)"

if ((fails > 0)); then
	printf 'prepare-restored-cache-test: %d failed\n' "$fails" >&2
	exit 1
fi
echo 'prepare-restored-cache-test: all assertions passed'
