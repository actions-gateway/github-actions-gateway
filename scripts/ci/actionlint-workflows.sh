#!/usr/bin/env bash
#
# actionlint every workflow under .github/workflows/; actionlint finds them
# itself from the git root, so there is no file list here. Fails outright with
# no shellcheck on PATH, because actionlint then skips every `run:` block and
# still exits 0. What it covers:
# docs/development/testing.md § "The actionlint gate".
#
# Backs `make actionlint` and the `actionlint` job in unit-test.yml.
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
# shellcheck source=scripts/lib/common.sh
source "$REPO_ROOT/scripts/lib/common.sh"

main() {
	cd "$REPO_ROOT"
	require_cmd shellcheck "https://github.com/koalaman/shellcheck#installing"

	local actionlint="${ACTIONLINT:-$REPO_ROOT/.build/actionlint}"
	if [[ ! -x "$actionlint" ]]; then
		echo "actionlint not built at $actionlint — run: make actionlint" >&2
		exit 1
	fi

	echo "==> actionlint .github/workflows/"
	"$actionlint" -no-color
}

main "$@"
