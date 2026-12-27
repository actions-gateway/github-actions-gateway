#!/usr/bin/env bash
#
# bake-chart-digests.sh — write a release's image digests into a chart's
# values.yaml, so the published chart installs with none passed. Also lists each
# with its repository, as VALUES_PATH=REPOSITORY@DIGEST, in
# CHART_DIR/image-digests.txt, which the chart's NOTES.txt compares the
# installed images with.
#
# Usage:
#   scripts/release/bake-chart-digests.sh CHART_DIR VALUES_PATH=DIGEST...
#   scripts/release/bake-chart-digests.sh charts/actions-gateway \
#     gmc.image.digest=sha256:<64 hex> agc.image.digest=sha256:<64 hex>
#
# Each path must hold an empty digest. Exits 1 and leaves the file alone when a
# digest is malformed, a path is missing, repeated or already set, or no
# repository sits beside it. Edits the
# line in place because a YAML round trip would reflow the comments that
# `helm show values` prints.
set -euo pipefail
shopt -s inherit_errexit

die() {
	printf 'bake-chart-digests: %s\n' "$1" >&2
	exit 1
}

(($# >= 2)) || die "usage: $(basename "$0") CHART_DIR VALUES_PATH=DIGEST..."
values="$1/values.yaml"
shift
[[ -f "$values" ]] || die "no such file: $values"

for pin in "$@"; do
	[[ "$pin" =~ ^[A-Za-z0-9_.]+=sha256:[0-9a-f]{64}$ ]] ||
		die "'$pin' is not VALUES_PATH=sha256:<64 hex digits>"
done

baked="$(mktemp)"
listed="$(mktemp)"
trap 'rm -f "$baked" "$listed"' EXIT

awk -v pins="$*" -v listed="$listed" '
	BEGIN {
		n = split(pins, list, " ")
		for (i = 1; i <= n; i++) {
			eq = index(list[i], "=")
			path = substr(list[i], 1, eq - 1)
			if (path in want) { print "path given twice: " path > "/dev/stderr"; bad = 1 }
			want[path] = substr(list[i], eq + 1)
			order[i] = path
		}
	}
	# A mapping key at two-space depth: keep the path to it in key[].
	match($0, /^ *[A-Za-z0-9_-]+:/) {
		name = substr($0, 1, RLENGTH - 1)
		depth = match(name, /[^ ]/) - 1
		sub(/^ */, "", name)
		level = depth / 2
		key[level] = name
		path = key[0]
		for (i = 1; i <= level; i++) path = path "." key[i]
		if (name == "repository") repository[path] = $2
		if (path in want) {
			if ($0 !~ /: ""$/) { print "not an empty string: " path > "/dev/stderr"; bad = 1 }
			sub(/""$/, "\"" want[path] "\"")
			seen[path]++
		}
	}
	{ print }
	END {
		for (path in want) if (seen[path] != 1) {
			print "found " seen[path] + 0 " times, expected once: " path > "/dev/stderr"; bad = 1
		}
		for (i = 1; i <= n; i++) {
			beside = order[i]
			sub(/[^.]*$/, "repository", beside)
			if (repository[beside] == "") { print "no repository beside " order[i] > "/dev/stderr"; bad = 1 }
			print order[i] "=" repository[beside] "@" want[order[i]] > listed
		}
		exit bad
	}
' "$values" >"$baked" || die "$values was left as it was"

cat "$baked" >"$values"
cat "$listed" >"${values%/*}/image-digests.txt"
printf 'baked %d image digest(s) into %s\n' "$#" "$values"
