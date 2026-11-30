#!/usr/bin/env bash
#
# Tests for scripts/dev/ci-wait-report.py's report, over a hand-built window
# whose every figure is worked out below. Fetching is not exercised: it is a
# pass-through to `gh api`, and --from reads exactly what a fetch writes.
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
SCRIPT="${REPO_ROOT}/scripts/dev/ci-wait-report.sh"

WORKDIR="$(mktemp -d)"
trap 'rm -rf "${WORKDIR}"' EXIT

fails=0

expect_line() {
	local name="$1" want="$2" report="$3"
	if grep -qF -- "${want}" <<<"${report}"; then
		echo "ok   ${name}"
	else
		printf 'FAIL %s: no line containing\n  %s\nin\n%s\n' "${name}" "${want}" "${report}" >&2
		fails=$((fails + 1))
	fi
}

# Run 4 is a re-run of run 1's commit; run 99's job belongs to no fetched run.
mkdir -p "${WORKDIR}/w"
printf '%s\n' \
	$'id\tworkflow\tevent\tconclusion\tcreated_at\thead_sha\tattempt' \
	$'1\twf-a\tpull_request\tsuccess\t2026-01-01T00:00:00Z\tsha1\t1' \
	$'2\twf-b\tpull_request\tsuccess\t2026-01-01T00:00:00Z\tsha1\t1' \
	$'3\twf-a\tmerge_group\tsuccess\t2026-01-01T01:00:00Z\tsha2\t1' \
	$'4\twf-a\tpull_request\tsuccess\t2026-01-01T02:00:00Z\tsha1\t2' \
	>"${WORKDIR}/w/runs.tsv"
printf '%s\n' \
	$'run_id\tname\tconclusion\tcreated_at\tstarted_at\tcompleted_at' \
	$'1\tchanges\tsuccess\t2026-01-01T00:00:00Z\t2026-01-01T00:00:00Z\t2026-01-01T00:00:30Z' \
	$'1\tbuild\tsuccess\t2026-01-01T00:00:30Z\t2026-01-01T00:02:30Z\t2026-01-01T00:05:30Z' \
	$'2\tlint\tsuccess\t2026-01-01T00:00:00Z\t2026-01-01T00:00:00Z\t2026-01-01T00:04:00Z' \
	$'2\twf-b-gate\tsuccess\t2026-01-01T00:05:30Z\t2026-01-01T00:05:30Z\t2026-01-01T00:05:40Z' \
	$'2\tnever-ran\tskipped\t2026-01-01T00:00:00Z\t2026-01-01T00:00:00Z\t2026-01-01T00:00:00Z' \
	$'3\tchanges\tsuccess\t2026-01-01T01:00:00Z\t2026-01-01T01:01:00Z\t2026-01-01T01:01:20Z' \
	$'4\trerun-job\tsuccess\t2026-01-01T02:00:00Z\t2026-01-01T02:00:00Z\t2026-01-01T02:10:00Z' \
	$'99\torphan\tsuccess\t2026-01-01T00:00:00Z\t2026-01-01T00:00:00Z\t2026-01-01T09:00:00Z' \
	>"${WORKDIR}/w/jobs.tsv"

report="$("${SCRIPT}" --from "${WORKDIR}/w" --cap 2)"

expect_line "counts runs and only the jobs that ran" \
	"4 runs, 6 jobs that ran" "${report}"
# PR: 2 min queued (build); 0.5 + 3 + 4 + 1/6 + 10 = 17.7 min ran; 2 of 5 under a minute.
expect_line "splits PR queue wait from run time" \
	"pull_request  jobs=    5  queued=       2  ran=     18  ratio= 0.1  under-1-min=40%" "${report}"
expect_line "splits merge-group queue wait from run time" \
	"merge_group   jobs=    1  queued=       1  ran=      0  ratio= 3.0  under-1-min=100%" "${report}"
# Busy 1,020 s; two jobs at once for 30 s + 90 s.
expect_line "measures time at the runner limit" \
	"runner limit 2: at the limit 12% of busy time, within 2 of it 100%; peak 2 running" "${report}"
# The re-run's job would stretch sha1's wall to 130 min; the gate never counts as last.
expect_line "keeps re-runs out of per-commit wall time and skips gates for last" \
	"pull_request  commits=   1  jobs p50=   4  wall p50=  5.7 p90=  5.7  last: build (1)" "${report}"
expect_line "reports merge-group commits" \
	"merge_group   commits=   1  jobs p50=   1  wall p50=  1.3 p90=  1.3  last: changes (1)" "${report}"

head -1 "${WORKDIR}/w/jobs.tsv" >"${WORKDIR}/w/jobs-empty.tsv"
mkdir -p "${WORKDIR}/e"
cp "${WORKDIR}/w/runs.tsv" "${WORKDIR}/e/runs.tsv"
cp "${WORKDIR}/w/jobs-empty.tsv" "${WORKDIR}/e/jobs.tsv"
expect_line "says so when nothing ran, rather than dividing by zero" \
	"no completed jobs in the window" "$("${SCRIPT}" --from "${WORKDIR}/e")"

if ((fails > 0)); then
	echo "ci-wait-report-test: ${fails} failure(s)" >&2
	exit 1
fi
echo "ci-wait-report-test: all assertions passed"
