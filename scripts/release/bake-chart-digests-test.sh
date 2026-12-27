#!/usr/bin/env bash
#
# Tests for bake-chart-digests.sh against the tracked charts' own values files.
# A release runs it once, on the chart it is about to sign, so each refusal is
# checked to leave the file as it was.
set -euo pipefail
shopt -s inherit_errexit

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SUBJECT="$SCRIPT_DIR/bake-chart-digests.sh"
REPO_ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

fails=0
ok() { printf 'ok   %s\n' "$1"; }
bad() {
	printf 'FAIL %s\n' "$1" >&2
	fails=$((fails + 1))
}

digest() { printf 'sha256:%064d\n' "$1"; }

# chart NAME [CHART] — a fresh chart directory holding that chart's tracked values.
chart() {
	local dir="$WORK/$1"
	rm -rf "$dir"
	mkdir -p "$dir"
	cp "$REPO_ROOT/charts/${2:-actions-gateway}/values.yaml" "$dir/values.yaml"
	printf '%s\n' "$dir"
}

ALL=("gmc.image.digest=$(digest 1)" "agc.image.digest=$(digest 2)"
	"proxy.image.digest=$(digest 3)" "wrapper.image.digest=$(digest 4)")

# refuses NAME WANT_TEXT DIR PIN... — the script must exit 1, say why, and leave
# the values file unchanged.
refuses() {
	local name="$1" want="$2" dir="$3" out rc=0
	shift 3
	cp "$dir/values.yaml" "$WORK/before"
	out="$("$SUBJECT" "$dir" "$@" 2>&1)" || rc=$?
	if [[ "$rc" != 1 || "$out" != *"$want"* ]]; then
		bad "$name (rc=$rc): $out"
	elif ! cmp -s "$WORK/before" "$dir/values.yaml"; then
		bad "$name: the values file changed"
	elif [[ -e "$dir/image-digests.txt" && "$dir" != "$WORK/bake" ]]; then
		bad "$name: it listed digests it did not write"
	else
		ok "$name"
	fi
}

# Four lines change and nothing else, each under its own image.
dir="$(chart bake)"
"$SUBJECT" "$dir" "${ALL[@]}" >/dev/null
got="$(awk '/^[a-z]+:/ { top = $1 } /^    digest:/ { print top, $2 }' "$dir/values.yaml")"
want="$(printf '%s "%s"\n' gmc: "$(digest 1)" agc: "$(digest 2)" proxy: "$(digest 3)" wrapper: "$(digest 4)")"
if [[ "$got" == "$want" ]]; then ok 'each image gets its own digest'; else bad "each image gets its own digest: $got"; fi
changed="$(diff "$REPO_ROOT/charts/actions-gateway/values.yaml" "$dir/values.yaml" | grep -c '^>' || true)"
if [[ "$changed" == 4 ]]; then ok 'nothing but the four values changes'; else bad "$changed lines changed, want 4"; fi

want="$(for i in gmc:1 agc:2 proxy:3 wrapper:4; do
	printf '%s.image.digest=ghcr.io/actions-gateway/%s@%s\n' "${i%:*}" "${i%:*}" "$(digest "${i#*:}")"
done)"
if [[ "$(cat "$dir/image-digests.txt")" == "$want" ]]; then
	ok 'the chart lists each image it was released with'
else
	bad "the chart lists: $(cat "$dir/image-digests.txt")"
fi

oom="$(chart oom oom-reporter)"
"$SUBJECT" "$oom" "image.digest=$(digest 6)" >/dev/null
if grep -qxF "  digest: \"$(digest 6)\"" "$oom/values.yaml"; then
	ok 'the oom-reporter chart takes its one digest'
else
	bad 'the oom-reporter chart did not take its digest'
fi

refuses 'an already baked chart is refused' 'not an empty string: gmc.image.digest' "$dir" "${ALL[@]}"

dir="$(chart refuse)"
refuses 'an empty digest is refused' "'agc.image.digest=' is not" "$dir" "${ALL[0]}" agc.image.digest=
refuses 'a tag is refused' 'is not VALUES_PATH' "$dir" gmc.image.digest=v2.3.0
refuses 'a short digest is refused' 'is not VALUES_PATH' "$dir" gmc.image.digest=sha256:abc
refuses 'a path the chart lacks is refused' 'found 0 times, expected once: worker.image.digest' "$dir" \
	"${ALL[@]}" "worker.image.digest=$(digest 5)"
refuses 'a path given twice is refused' 'path given twice: gmc.image.digest' "$dir" \
	"${ALL[0]}" "gmc.image.digest=$(digest 5)"

sed -i.bak 's/^    repository: .*agc$//' "$dir/values.yaml"
refuses 'an image with no repository is refused' 'no repository beside agc.image.digest' "$dir" "${ALL[@]}"

if ((fails)); then
	printf '%d test(s) failed\n' "$fails" >&2
	exit 1
fi
printf 'all bake-chart-digests tests passed\n'
