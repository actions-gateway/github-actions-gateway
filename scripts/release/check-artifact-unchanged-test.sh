#!/usr/bin/env bash
# check-artifact-unchanged-test.sh — asserts both directions of the surface check.
#
# A leftover-detection check that only ever answers "changed" would pass every
# release and catch nothing, so each case here pins one direction against a fixture
# repo whose answer is known by construction.
set -euo pipefail
shopt -s inherit_errexit

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SUBJECT="$SCRIPT_DIR/check-artifact-unchanged.sh"
REPO_ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"
# shellcheck source=scripts/lib/common.sh
source "$REPO_ROOT/scripts/lib/common.sh"

pass=0
fail=0
ok() {
	printf '[check-artifact-unchanged-test] ok   %s\n' "$1"
	pass=$((pass + 1))
}
bad() {
	printf '[check-artifact-unchanged-test] FAIL %s\n' "$1" >&2
	fail=$((fail + 1))
}

# The subject derives the surface from publish.yml, so the fixture is this repo at
# two of its own commits rather than a synthetic tree: a synthetic repo would have
# no publish.yml to derive from, and stubbing one would test the stub.
run_case() {
	local desc="$1" want="$2" from="$3" to="$4"
	local out rc
	out="$(cd "$REPO_ROOT" && "$SUBJECT" "$from" "$to" 2>&1)" && rc=0 || rc=$?
	die_if_killed "$desc" "$rc" "$want"
	if [[ "$rc" == "$want" ]]; then
		ok "$desc"
	else
		bad "$desc (want exit $want, got $rc)"
		printf '       %s\n' "$out" >&2
	fi
}

# Usage errors are exit 2, distinct from a real finding, so a caller cannot read a
# broken invocation as "the artifact changed".
run_case "no arguments is a usage error"        2 "" ""
run_case "a ref that is not a commit is exit 2" 2 "definitely-not-a-ref" "HEAD"

# Same commit both ends: an empty diff cannot contain a shipped file.
head_sha="$(cd "$REPO_ROOT" && git rev-parse HEAD)"
run_case "an empty window is unchanged" 0 "$head_sha" "$head_sha"

# has_parent COMMIT — is this commit's parent actually in the clone?
#
# CI checks out at depth 1 (actions/checkout defaults there), so a commit's
# parent is usually absent and `COMMIT^` does not resolve. The two cases below
# need a real two-commit window, so they say they were skipped rather than
# failing on the clone's shape or, worse, passing for the wrong reason.
has_parent() {
	git -C "$REPO_ROOT" rev-parse --verify --quiet "${1}^{commit}" >/dev/null 2>&1 &&
		git -C "$REPO_ROOT" rev-parse --verify --quiet "${1}^^{commit}" >/dev/null 2>&1
}

# Direction that matters most: a markdown file that ships. charts/ is a packaged
# tree, so a chart README is on the surface while carrying no semver weight — the
# case that separates this check from the semver floor.
chart_readme_commit="$(cd "$REPO_ROOT" && git log -1 --format=%H -- charts/actions-gateway/README.md 2>/dev/null || true)"
if [[ -n "$chart_readme_commit" ]] && has_parent "$chart_readme_commit"; then
	run_case "a chart README counts as shipped" 1 "${chart_readme_commit}^" "$chart_readme_commit"
else
	printf '[check-artifact-unchanged-test] SKIP chart README case (commit or its parent absent — shallow clone)\n'
fi

# And the negative: a docs page outside every packaged tree must not trip it.
doc_commit="$(cd "$REPO_ROOT" && git log -1 --format=%H -- docs/development/testing.md 2>/dev/null || true)"
if [[ -n "$doc_commit" ]] && has_parent "$doc_commit"; then
	changed="$(cd "$REPO_ROOT" && git diff --name-only "${doc_commit}^..${doc_commit}")"
	if [[ "$(printf '%s\n' "$changed" | grep -cv '^docs/' || true)" == "0" ]]; then
		run_case "a docs-only commit is unchanged" 0 "${doc_commit}^" "$doc_commit"
	else
		printf '[check-artifact-unchanged-test] SKIP docs-only case (newest such commit is mixed)\n'
	fi
else
	printf '[check-artifact-unchanged-test] SKIP docs-only case (commit or its parent absent — shallow clone)\n'
fi

# A tool that could not run is exit 2, never 1. Exit 1 means "the released surface
# moved" and callers act on it — the freeze watch retires the candidate it names —
# so a crash reported as a finding would retire one nothing ever measured. Posed
# with a clone that has no working tree, where semverfloor cannot read publish.yml.
# The clone is `--shared`, so it costs no object copy; a shallow CI clone may
# refuse it, which is a skip rather than a failure.
# The window must be non-empty: an empty diff never reaches the tool, so it would
# pass for the wrong reason.
nowt="$(mktemp -d)/nowt"
if has_parent "$head_sha" &&
	git clone --shared --quiet --no-checkout --no-tags "$REPO_ROOT" "$nowt" 2>/dev/null; then
	git -C "$nowt" config maintenance.auto false
	nowt_rc=0
	nowt_out="$( (cd "$nowt" && "$SUBJECT" "${head_sha}^" "$head_sha" 2>&1) )" || nowt_rc=$?
	die_if_killed "a semverfloor that cannot run" "$nowt_rc"
	if [[ "$nowt_rc" -eq 2 && "$nowt_out" == *"semverfloor -ships failed"* ]]; then
		ok "a semverfloor that cannot run is exit 2, not a finding"
	else
		bad "a semverfloor that cannot run is exit 2, not a finding (got exit $nowt_rc)"
		printf '       %s\n' "$nowt_out" >&2
	fi
	rm -rf "$(dirname "$nowt")"
else
	printf '[check-artifact-unchanged-test] SKIP tool-failure case (shallow clone: no parent, or clone refused)\n'
fi

# The other exit-2 branch: the tool never builds at all. Posed with a `go` on
# PATH that refuses and an empty DEVTOOL_BIN_DIR, so no cached binary skips the
# build. This is the half a no-working-tree clone cannot reach —
# there the build succeeds from the real checkout and it is `-ships` that fails.
# Asserted on the message, not the code, because both branches exit 2 and only
# the message says which one ran.
#
# Deliberately unguarded, and an empty window on purpose. The build runs before
# the diff is taken, so it is reached whatever the window holds; the `-ships`
# case above needs a real two-commit window only because an empty diff never
# reaches the tool at all. Guarding this one on `has_parent` as well — the
# obvious move, since it sits next to a case that needs it — skips it on CI's
# depth-1 clone, which is the checkout where the exit-2 class most needs a
# verdict and the one where a caller acts on the answer.
stub_bin="$(mktemp -d)/bin"
mkdir -p "$stub_bin"
printf '#!/usr/bin/env bash\nexit 1\n' >"$stub_bin/go"
chmod +x "$stub_bin/go"
build_case_rc=0
build_case_out="$( (cd "$REPO_ROOT" && PATH="$stub_bin:$PATH" DEVTOOL_BIN_DIR="$(dirname "$stub_bin")/out" \
	"$SUBJECT" "$head_sha" "$head_sha" 2>&1) )" || build_case_rc=$?
	die_if_killed "a semverfloor that cannot build" "$build_case_rc"
if [[ "$build_case_rc" -eq 2 && "$build_case_out" == *"could not build semverfloor"* ]]; then
	ok "a semverfloor that cannot build is exit 2, not a finding"
else
	bad "a semverfloor that cannot build is exit 2, not a finding (got exit $build_case_rc)"
	printf '       %s\n' "$build_case_out" >&2
fi
rm -rf "$(dirname "$stub_bin")"

# --lane (Q1103). Each window is one synthetic commit on top of HEAD, written to a
# private object directory with the repository's own as an alternate, so the cases
# run on CI's depth-1 clone and leave nothing behind in .git. The subject reads
# publish.yml from the real working tree and the lane's workflow from each ref.
objs="$(mktemp -d)"
export GIT_OBJECT_DIRECTORY="$objs"
GIT_ALTERNATE_OBJECT_DIRECTORIES="$(git -C "$REPO_ROOT" rev-parse --path-format=absolute --git-common-dir)/objects"
export GIT_ALTERNATE_OBJECT_DIRECTORIES
export GIT_AUTHOR_NAME=test GIT_AUTHOR_EMAIL=test@example.com
export GIT_COMMITTER_NAME=test GIT_COMMITTER_EMAIL=test@example.com

# synth_commit PATH... — a commit on HEAD whose only change is a new line appended
# to each PATH. Prints its SHA.
synth_commit() {
	local index="$objs/index" p blob tree
	GIT_INDEX_FILE="$index" git -C "$REPO_ROOT" read-tree HEAD
	for p in "$@"; do
		blob="$({ git -C "$REPO_ROOT" show "HEAD:$p"; echo '// q1103'; } | git -C "$REPO_ROOT" hash-object -w --stdin)"
		GIT_INDEX_FILE="$index" git -C "$REPO_ROOT" update-index --cacheinfo "100644,$blob,$p"
	done
	tree="$(GIT_INDEX_FILE="$index" git -C "$REPO_ROOT" write-tree)"
	git -C "$REPO_ROOT" commit-tree "$tree" -p HEAD -m q1103
}

# run_lane_case DESC WANT FROM TO [ARG...] — run_case with arguments ahead of the refs.
run_lane_case() {
	local desc="$1" want="$2" from="$3" to="$4" out rc
	shift 4
	out="$(cd "$REPO_ROOT" && "$SUBJECT" "$@" "$from" "$to" 2>&1)" && rc=0 || rc=$?
	die_if_killed "$desc" "$rc" "$want"
	if [[ "$rc" == "$want" ]]; then
		ok "$desc"
	else
		bad "$desc (want exit $want, got $rc)"
		printf '       %s\n' "$out" >&2
	fi
}

agc_file="cmd/agc/internal/provisioner/admission.go"
gmc_file="cmd/gmc/internal/controller/shared_reconcile.go"
agc_commit="$(synth_commit "$agc_file")"
gmc_commit="$(synth_commit "$gmc_file")"

# The release that filed Q1103: an AGC change, which the Calico lane never runs for.
run_lane_case "no --lane: an AGC change moves the surface" 1 "$head_sha" "$agc_commit"
run_lane_case "--lane e2e-calico.yml: an AGC change is outside it" 0 "$head_sha" "$agc_commit" --lane e2e-calico.yml
run_lane_case "--lane e2e-test.yml: an AGC change is inside it" 1 "$head_sha" "$agc_commit" --lane e2e-test.yml
run_lane_case "--lane e2e-calico.yml: a GMC change is inside it" 1 "$head_sha" "$gmc_commit" --lane e2e-calico.yml
run_lane_case "--lane accepts a workflow path" 1 "$head_sha" "$gmc_commit" --lane .github/workflows/e2e-calico.yml
run_lane_case "--lane naming no workflow is exit 2" 2 "$head_sha" "$agc_commit" --lane no-such-lane.yml
run_lane_case "--lane with no value is a usage error" 2 "$head_sha" "$agc_commit" --lane ""

# A filter narrowed inside the window must not hide the change: the lane's patterns
# are read at both ends. The `to` side drops cmd/gmc from the Calico filter.
narrowed_blob="$(git -C "$REPO_ROOT" show HEAD:.github/workflows/e2e-calico.yml |
	awk -v pat="'cmd/gmc/**'" 'index($0, pat) == 0' | git -C "$REPO_ROOT" hash-object -w --stdin)"
GIT_INDEX_FILE="$objs/index" git -C "$REPO_ROOT" read-tree "$gmc_commit"
GIT_INDEX_FILE="$objs/index" git -C "$REPO_ROOT" update-index --cacheinfo "100644,$narrowed_blob,.github/workflows/e2e-calico.yml"
narrowed_commit="$(git -C "$REPO_ROOT" commit-tree "$(GIT_INDEX_FILE="$objs/index" git -C "$REPO_ROOT" write-tree)" -p HEAD -m q1103)"
if git -C "$REPO_ROOT" show "$narrowed_commit:.github/workflows/e2e-calico.yml" | grep -qF "'cmd/gmc/**'"; then
	bad "fixture: the narrowed filter still names cmd/gmc"
else
	run_lane_case "--lane reads the filter at both ends of the window" 1 "$head_sha" "$narrowed_commit" --lane e2e-calico.yml
fi

# The Dockerfile (Q1377). A path cannot say what changed inside it, so the check
# hands semverfloor the window and it compares the published stages at both ends.
# synth_dockerfile_commit AWK — a commit on HEAD whose Dockerfile is AWK's output.
synth_dockerfile_commit() {
	local blob
	blob="$(git -C "$REPO_ROOT" show HEAD:Dockerfile | awk "$1" | git -C "$REPO_ROOT" hash-object -w --stdin)"
	GIT_INDEX_FILE="$objs/index" git -C "$REPO_ROOT" read-tree HEAD
	GIT_INDEX_FILE="$objs/index" git -C "$REPO_ROOT" update-index --cacheinfo "100644,$blob,Dockerfile"
	git -C "$REPO_ROOT" commit-tree "$(GIT_INDEX_FILE="$objs/index" git -C "$REPO_ROOT" write-tree)" -p HEAD -m q1377
}
# Every image compiles in a stage built FROM golang, so moving its digest moves them all.
base_bump_commit="$(synth_dockerfile_commit '/^FROM .*golang:[^@]*@sha256:/ && !done { sub(/@sha256:[0-9a-f]+/, "@sha256:" sprintf("%064d", 0)); done = 1 } { print }')"
comment_commit="$(synth_dockerfile_commit '{ print } END { print "# q1377: a comment changes no stage" }')"
if [[ "$(git -C "$REPO_ROOT" diff --name-only "$head_sha" "$base_bump_commit")" != Dockerfile ]]; then
	bad "fixture: the base-bump commit does not change exactly the Dockerfile"
else
	run_case "a Dockerfile base bump moves the surface" 1 "$head_sha" "$base_bump_commit"
fi
if [[ "$(git -C "$REPO_ROOT" diff --name-only "$head_sha" "$comment_commit")" != Dockerfile ]]; then
	bad "fixture: the comment commit does not change exactly the Dockerfile"
else
	run_case "a comment-only Dockerfile edit is unchanged" 0 "$head_sha" "$comment_commit"
fi

unset GIT_OBJECT_DIRECTORY GIT_ALTERNATE_OBJECT_DIRECTORIES
rm -rf "$objs"

printf '[check-artifact-unchanged-test] %d passed, %d failed\n' "$pass" "$fail"
[[ "$fail" -eq 0 ]]
