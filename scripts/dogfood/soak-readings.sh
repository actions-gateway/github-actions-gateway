#!/usr/bin/env bash
#
# soak-readings.sh — render a window's soak readings as the markdown rows that
# go into the v2 GA plan's Phase 1 readings table (docs/operations/release.md
# § "The legs the gate runs", step 6). It does not edit the plan: whether a
# criterion is now met is a human's call. It never invents a row for an absent
# reading, so a window that took two of three renders two rows.
#
# Usage: scripts/dogfood/soak-readings.sh [--file PATH] [--format rows|json]
# Options and exit status: --help.
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
# shellcheck source=scripts/lib/common.sh
source "${REPO_ROOT}/scripts/lib/common.sh"

READINGS_FILE="${REPO_ROOT}/tmp/soak-readings.jsonl"
FORMAT="rows"

usage() {
	cat <<'USAGE'
Render a window's soak readings as the markdown rows that go into the v2 GA
plan's Phase 1 readings table.

Usage:
  scripts/dogfood/soak-readings.sh [--file PATH] [--format rows|json]

  --file    the readings stream (default: tmp/soak-readings.jsonl, the path
            validate-release.sh writes through RELEASE_READINGS_FILE)
  --format  rows (default) markdown table rows; json the raw records

Exit: 0 rows rendered, 1 the stream holds no readings or the usage is bad.
USAGE
}

while (($#)); do
	case "$1" in
	--file)
		[[ -n "${2:-}" ]] || die "--file needs a path"
		READINGS_FILE="$2"
		shift 2
		;;
	--format)
		[[ "${2:-}" =~ ^(rows|json)$ ]] || die "--format takes rows or json"
		FORMAT="$2"
		shift 2
		;;
	-h | --help)
		usage
		exit 0
		;;
	*) die "unknown argument: $1" ;;
	esac
done

require_cmd jq "https://jqlang.github.io/jq/download/"

[[ -r "${READINGS_FILE}" ]] || {
	echo "no readings at ${READINGS_FILE}" >&2
	echo "  A window writes it; if one has run, check RELEASE_READINGS_FILE." >&2
	exit 1
}

# Last record per id and criterion wins. A gate re-run inside one window
# appends rather than truncating — deliberately, so a re-run cannot destroy the
# earlier reading — and the newest record is the one that describes the cluster
# now. The criterion is in the key because one id can carry several readings
# (the Dragonfly back end's three) and one reading can be taken per leg (the census, once per
# mirror back end), and an id alone would render only the newest of them.
records="$(jq -sc '
	map(select(.kind == "reading"))
	| group_by([.id, .criterion])
	| map(max_by(.t))
	| sort_by(.id, .criterion)' "${READINGS_FILE}")"

count="$(jq -r 'length' <<<"${records}")"
((count > 0)) || {
	echo "no readings in ${READINGS_FILE}" >&2
	exit 1
}

if [[ "${FORMAT}" == "json" ]]; then
	jq '.' <<<"${records}"
	exit 0
fi

# The verdict vocabulary is closed (progress.sh § progress_reading), so an
# unknown one is rendered loudly rather than blankly: it means the writer and
# this renderer have drifted apart.
#
# `not-taken` gets its own symbol and is never a failure: a window that could
# not produce a reading has said nothing about the criterion.
#
# A `|` in a detail (kubectl and gcloud output, which this repo does not
# control) ends the markdown cell and shifts every column after it.
jq -r '
	def cell: tostring | gsub("\\|"; "\\|");
	.[] |
	(if   .verdict == "pass"      then "✅ Taken, positive"
	 elif .verdict == "finding"   then "⚠️ Taken, negative"
	 elif .verdict == "not-taken" then "🔲 Not taken"
	 else "❓ unknown verdict \(.verdict)" end) as $v |
	"| \(.id | cell) | \(.criterion | cell) | \($v) | \(.detail | cell) | `\(.rc)` on `\(.cluster)`, \(.t | strftime("%Y-%m-%d")) |"
	' <<<"${records}"
