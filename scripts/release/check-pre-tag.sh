#!/usr/bin/env bash
# check-pre-tag.sh — may this commit be tagged as this stable release?
#
#   scripts/release/check-pre-tag.sh <vX.Y.Z> [ref]
#
# Runs, in parallel, the checks that bind at a stable tag. The ones that read the
# current release run with GAG_RELEASE_TAG set, so they give the verdict they
# will give on `main` once the tag exists. `ref` defaults to origin/main, and the
# checkout must match it, because the docs checks read files.
#
# Exit 0 when every check passed, 1 when one failed, 2 when nothing was measured.
# check-gates-green.sh is separate: it exits 1 on any path-skipped gate.
set -euo pipefail
shopt -s inherit_errexit

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

die() {
	echo "check-pre-tag: $1" >&2
	exit 2
}

[[ $# -ge 1 && $# -le 2 && "$1" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] ||
	die "usage: $(basename "$0") <vX.Y.Z> [ref]"
version="$1"
ref="${2:-origin/main}"

cd "$(git rev-parse --show-toplevel)"
git rev-parse --verify --quiet "${ref}^{commit}" >/dev/null || die "not a commit: ${ref}"
if git rev-parse --verify --quiet "refs/tags/${version}" >/dev/null; then
	die "${version} is already tagged"
fi
[[ -n "$(git tag --list "${version}-*")" ]] || die "no candidate of ${version} is tagged (fetch tags)"
git diff --quiet "$ref" -- || die "this checkout differs from ${ref}, and the docs checks read the checkout"

# Pages whose install commands name a release. At the tag they hold placeholders:
# a digest there is the previous release's, and would install its images.
digest_pages=(
	README.md
	docs/index.md
	docs/oom-reporter.md
	docs/operations/gitops.md
	docs/operations/install.md
	docs/operations/upgrade.md
)
for page in "${digest_pages[@]}"; do
	[[ -f "$page" ]] || die "no such page: ${page}"
done

rc=0
if stale="$(grep -nE 'sha256:[0-9a-f]{64}' "${digest_pages[@]}")"; then
	printf 'check-pre-tag: install commands carry the previous release'"'"'s image digests:\n%s\n' "$stale" >&2
	rc=1
fi

# Tests only: a directory of stand-ins for the delegated checks.
checks="${CHECK_PRE_TAG_SCRIPTS:-$SCRIPT_DIR/..}"
export GAG_RELEASE_TAG="$version"
"$SCRIPT_DIR/../ci/run-parallel.sh" \
	"freeze:$checks/release/check-candidate-covers-main.sh $ref" \
	"vuln-policy:$checks/release/check-vuln-policy.sh $ref" \
	"release-pins:$checks/docs/check-release-pins.sh" \
	"roadmap:$checks/docs/check-roadmap.sh" || rc=1

if ((rc)); then
	echo "check-pre-tag: do not tag ${version} at ${ref}" >&2
	exit 1
fi
echo "check-pre-tag: ${version} may be tagged at $(git rev-parse --short "${ref}^{commit}")"
