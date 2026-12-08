#!/usr/bin/env bash
#
# Unit tests for scripts/release/operator-caveats-since.sh: a caveat on any
# operator page is reported, and one on the maintainers' release.md is not.
# Runs under `make check` (via `make scripts-test`).
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
SCRIPT="$REPO_ROOT/scripts/release/operator-caveats-since.sh"

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

fails=0

fail() {
	echo "FAIL: $*" >&2
	fails=$((fails + 1))
}

git_q() {
	git -C "$WORK" -c user.name=test -c user.email=test@example.com "$@" >/dev/null
}

mkdir -p "$WORK/docs/operations"
for page in upgrade troubleshooting security-operations release; do
	printf '# %s\n\nSeed text.\n' "$page" >"$WORK/docs/operations/$page.md"
done
git_q init -q
git_q config maintenance.auto false
git_q add -A
git_q commit -q -m seed
git_q tag v0.1.0

printf -- '- **Keep the flag on cosign v3.** A caveat on a feature page.\n' >>"$WORK/docs/operations/security-operations.md"
printf -- '- **Tag from origin/main.** A maintainer step, not an operator caveat.\n' >>"$WORK/docs/operations/release.md"
git_q add -A
git_q commit -q -m change

out="$(cd "$WORK" && "$SCRIPT" v0.1.0)"

grep -qF '=== docs/operations/security-operations.md' <<<"$out" ||
	fail "a caveat on security-operations.md was not reported"
grep -qF 'Keep the flag on cosign v3.' <<<"$out" ||
	fail "the security-operations.md bullet text is missing"
if grep -qF 'docs/operations/release.md' <<<"$out"; then
	fail "release.md was reported, but it is the maintainers' runbook"
fi

if (cd "$WORK" && "$SCRIPT" --quiet v0.1.0); then :; else
	fail "--quiet exited non-zero although an operator page changed"
fi

if ((fails)); then
	echo "operator-caveats-since-test: $fails failure(s)" >&2
	exit 1
fi
echo "operator-caveats-since-test: ok"
