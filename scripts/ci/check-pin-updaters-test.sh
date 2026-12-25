#!/usr/bin/env bash
#
# Unit tests for scripts/ci/check-pin-updaters.sh, over throwaway repos. What
# counts as a pin and as covered is tested in devtools/ci/pincover; these cover
# the script around it: exit codes, and that an untracked file is scanned.
#
# Runs under `make check` (via `make scripts-test`) and the CI scripts-test job.
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
# shellcheck source=scripts/lib/common.sh
source "$REPO_ROOT/scripts/lib/common.sh"

GATE="$REPO_ROOT/scripts/ci/check-pin-updaters.sh"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT INT TERM

fails=0

# expect NAME WANT_STATUS WANT_TEXT — run the gate in $WORK/repo.
expect() {
	local name="$1" want="$2" text="$3" status=0
	(cd "$WORK/repo" && "$GATE") >"$WORK/log" 2>&1 || status=$?
	die_if_killed "$name" "$status" "$want"
	if ((status == want)) && grep -qF -- "$text" "$WORK/log"; then
		printf 'ok   %s\n' "$name"
	else
		printf 'FAIL %s: want exit %d naming "%s", got %d:\n' "$name" "$want" "$text" "$status" >&2
		cat "$WORK/log" >&2
		fails=$((fails + 1))
	fi
}

mkdir -p "$WORK"/repo/{docs/development,.github,scripts/ci,updatecli.d}
cd "$WORK/repo"
git init -q
cat >docs/development/dependency-updates.md <<'EOF'
## Deliberately manual pins

- **`NODE_IMAGE`** follows the Kubernetes version under test.
EOF
cat >.github/dependabot.yml <<'EOF'
updates:
  - {package-ecosystem: gomod, directory: "/"}
EOF
cat >updatecli.d/tool.yaml <<'EOF'
targets:
  pins:
    kind: file
    spec: {file: scripts/ci/pins.env, matchpattern: '(TOOL_VERSION=)v[0-9.]+'}
EOF
printf 'TOOL_VERSION=v1.2.3\nNODE_IMAGE=node:v1.35.5\n' >scripts/ci/pins.env
git add -A

expect 'a covered tree passes' 0 '2 pins and 1 updatecli targets checked, 0 finding(s)'

printf 'NEW_VERSION=1.0.0\n' >scripts/new.sh
expect 'an uncovered pin in an untracked file fails' 1 'scripts/new.sh:1: NEW_VERSION=1.0.0'
rm scripts/new.sh

printf 'TOOL_VERSION=1.2.3\nNODE_IMAGE=node:v1.35.5\n' >scripts/ci/pins.env
expect 'a matchpattern that stopped matching fails' 1 'matches nothing in scripts/ci/pins.env'
printf 'TOOL_VERSION=v1.2.3\nNODE_IMAGE=node:v1.35.5\n' >scripts/ci/pins.env

printf '## Renamed\n' >docs/development/dependency-updates.md
expect 'a missing manual section is an error' 2 'pincover:'

if ((fails)); then
	printf '\n%d test(s) failed\n' "$fails" >&2
	exit 1
fi
printf '\nall check-pin-updaters tests passed\n'
