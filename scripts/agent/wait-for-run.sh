#!/usr/bin/env bash
# wait-for-run.sh — wait for one GitHub Actions run to finish. Launch it as a
# background task: its exit is the notification.
#
#   scripts/agent/wait-for-run.sh <run-id> [max-seconds]
#
# Exit 0 when the run succeeded, 1 when it finished any other way, 2 when that
# could not be read: five failed reads in a row, or max-seconds (default 7200)
# passed. WAIT_INTERVAL sets the seconds between reads (default 30).
set -euo pipefail
shopt -s inherit_errexit

run="${1:-}"
max="${2:-7200}"
interval="${WAIT_INTERVAL:-30}"
if [[ $# -gt 2 || ! "$run" =~ ^[0-9]+$ || ! "$max" =~ ^[0-9]+$ || ! "$interval" =~ ^[1-9][0-9]*$ ]]; then
	echo "usage: $(basename "$0") <run-id> [max-seconds]" >&2
	exit 2
fi

errors=0
state="not read yet"
for ((i = 0; i <= max / interval; i++)); do
	if ((i > 0)); then sleep "$interval"; fi
	if state="$(gh run view "$run" --json status,conclusion --jq '.status + " " + .conclusion' 2>&1)"; then
		errors=0
	else
		errors=$((errors + 1))
		echo "wait-for-run: read failed (${errors} in a row): ${state}" >&2
		if ((errors >= 5)); then exit 2; fi
		continue
	fi
	case "$state" in
	"completed success")
		echo "wait-for-run: run ${run} succeeded"
		exit 0
		;;
	completed*)
		echo "wait-for-run: run ${run} finished: ${state#completed }" >&2
		exit 1
		;;
	esac
done
echo "wait-for-run: run ${run} had not finished after ${max}s: ${state}" >&2
exit 2
