# Shared helpers for the scripts/ tree. Source, don't execute:
#
#   REPO_ROOT="$(git rev-parse --show-toplevel)"
#   # shellcheck source=scripts/lib/common.sh
#   source "$REPO_ROOT/scripts/lib/common.sh"
#
# Callers must set REPO_ROOT before sourcing and have `set -euo pipefail`
# active (every script in this repo does, per the bash conventions).
# shellcheck shell=bash

# require_cmd NAME INSTALL_URL — fail fast with an install hint when a tool a
# gate needs is missing from PATH.
require_cmd() {
	local name="$1" url="$2"
	command -v "$name" >/dev/null 2>&1 || {
		echo "$name not found on PATH — install: $url" >&2
		exit 1
	}
}

# step MESSAGE — print a blank line then a "==> MESSAGE" progress header to
# stdout. die MESSAGE — print a blank line then "ERROR: MESSAGE" to stderr and
# exit 1. Both are the plain progress/abort idiom the live-probe scripts share
# (probe-live-run.sh, probe-investigations-cd.sh); kept here so they stay one
# implementation rather than a per-script copy.
step() { echo; echo "==> $*"; }
die() { echo; echo "ERROR: $*" >&2; exit 1; }

# die_if_killed NAME RC [WANT] — exit with RC when it is a signal death (above
# 128) and not the status the caller wanted, so run-parallel.sh classifies the
# suite as KILLED rather than FAILED: docs/development/bash-style.md § Shared
# helpers and Makefile wiring. 128 itself is not a signal death: git spends it
# on any fatal error.
#
# WANT, when given, is the status the caller wanted, so a suite that
# deliberately asserts a kill (run-parallel-test.sh expects 137 and 143) is
# left alone.
die_if_killed() {
	local name="$1" rc="$2" want="${3:-}"
	(( rc > 128 )) || return 0
	if [[ -n "$want" ]] && (( rc == want )); then
		return 0
	fi
	printf 'KILLED %s: signal %d (exit %d) ended the command before it reached a verdict\n' \
		"$name" "$(( rc - 128 ))" "$rc" >&2
	exit "$rc"
}

# gh_run_jobs RUN_ID — print a workflow run's jobs JSON. Returns 1, printing
# nothing, when `gh` fails or the run lists no job: a caller that took either for an
# empty list would find no skipped or failed job in it. Output counts only when `gh`
# succeeds, because a failed `gh api` prints the error body to stdout (gh 2.103.3).
#
# per_page rather than --paginate, which emits one JSON document per page.
gh_run_jobs() {
	local out
	out="$(gh api "repos/{owner}/{repo}/actions/runs/$1/jobs?per_page=100" 2>/dev/null)" || return 1
	jq -e '.jobs | length > 0' <<<"$out" >/dev/null 2>&1 || return 1
	printf '%s\n' "$out"
}

# git_candidates PATHSPEC... — emit the git-known paths matching PATHSPEC, one
# per line: tracked (--cached) PLUS untracked-and-not-gitignored (--others
# --exclude-standard). With no PATHSPEC, the whole worktree. Why the untracked
# half: docs/development/testing.md § Gates scan present files, not just tracked
# ones.
#
# core.quotePath=false keeps a non-ASCII path literal rather than C-quoted, so
# select_present_files does not silently drop it. Impure (queries git) and
# cwd-sensitive: call it with the repo root as the working directory.
git_candidates() {
	git -c core.quotePath=false ls-files --cached --others --exclude-standard -- "$@"
}

# shell_candidates — the git-known shell scripts the shell gates read: every
# `*.sh` in the tree, less the vendored trees and test fixtures, which this repo
# may not reformat. Exclusion rather than an allowlist of roots, so a script
# written somewhere new is covered unless somebody opts it out. Shared
# by the shellcheck and errexit-prologue gates; same contract as git_candidates.
shell_candidates() {
	git_candidates '*.sh' ':(exclude,glob)**/vendor/**' ':(exclude,glob)**/testdata/**'
}

# select_present_files — read candidate paths on stdin, emit the ones a reader
# can open, in input order, dropping a deleted-but-tracked path and the
# duplicates `--cached` lists once per merge stage. Pure (reads stdin, stats
# paths). Drains all of stdin, so a `git_candidates | select_present_files`
# pipeline under `set -o pipefail` reports a failing candidate query instead of
# an empty file set. Asserted by scripts/ci/shellcheck-scripts-test.sh.
#
# The seen-set is an associative array: a substring test against an
# accumulating string is O(N^2) over the whole tree. It is named `seen_paths`
# rather than `seen` because shellcheck carries a sourced file's declarations
# into the sourcing script, where a `local seen=0` then warns (SC2178).
select_present_files() {
	local path
	local -A seen_paths=()
	while IFS= read -r path; do
		[[ -n "$path" ]] || continue
		[[ -f "$path" ]] || continue
		[[ -n "${seen_paths[$path]:-}" ]] && continue
		seen_paths[$path]=1
		printf '%s\n' "$path"
	done
}

# gh_curl DESCRIPTION METHOD URL [EXTRA_CURL_ARGS...] — make a GitHub API call,
# print the response body, and die() with the status and body when the HTTP code
# is not 2xx. Deliberately does NOT pass curl -f: error responses must be
# captured and shown, not swallowed. Extra args (auth headers, -d payloads) are
# forwarded verbatim after the URL. Shared by the live-probe scripts.
gh_curl() {
	local description="$1" method="$2" url="$3"
	shift 3
	local resp http_code body
	resp=$(curl -s -w '\n__HTTP_STATUS__%{http_code}' -X "$method" "$url" "$@")
	http_code=$(echo "$resp" | grep '__HTTP_STATUS__' | sed 's/.*__HTTP_STATUS__//')
	body=$(echo "$resp" | grep -v '__HTTP_STATUS__')
	if [[ ! "$http_code" =~ ^2 ]]; then
		echo >&2
		echo "ERROR: $description failed (HTTP $http_code)" >&2
		echo "  URL: $method $url" >&2
		echo "  Response: $body" >&2
		exit 1
	fi
	echo "$body"
}

# confirm_or_exit MESSAGE — print MESSAGE then require an interactive y/yes
# before continuing; exit non-zero on anything else. ASSUME_YES=1 skips the
# prompt (automation). Gate billable or destructive operations with this so a
# fat-finger is a no-op rather than a cloud spend.
confirm_or_exit() {
	local message="$1" reply
	printf '%s\n' "$message"
	if [[ "${ASSUME_YES:-}" == "1" ]]; then
		echo "ASSUME_YES=1 set — skipping confirmation."
		return 0
	fi
	read -r -p "Proceed? [y/N] " reply
	if [[ "$reply" != "y" && "$reply" != "Y" && "$reply" != "yes" ]]; then
		echo "Aborted — no changes made." >&2
		exit 1
	fi
}

# gke_get_credentials_and_verify PROJECT ZONE CLUSTER — fetch kubeconfig for the
# named GKE cluster, then fail closed unless it became the active kubectl
# context. Every later kubectl/helm call runs against the current context, so
# this one assertion guards them all from landing on the wrong cluster (e.g. a
# production context that happened to be selected). Callers must require_cmd
# gcloud, kubectl, and gke-gcloud-auth-plugin (GKE kubeconfigs authenticate
# through that external plugin).
gke_get_credentials_and_verify() {
	# Names are gke_-prefixed (not project/zone/cluster) so shellcheck's SC2153
	# does not flag callers' ${PROJECT}/${ZONE}/${CLUSTER} as case-typos of them.
	local gke_project="$1" gke_zone="$2" gke_cluster="$3"
	echo "Fetching cluster credentials for ${gke_cluster}..."
	gcloud container clusters get-credentials "$gke_cluster" \
		--project="$gke_project" --zone="$gke_zone"
	local expected current
	expected="gke_${gke_project}_${gke_zone}_${gke_cluster}"
	current="$(kubectl config current-context)"
	if [[ "$current" != "$expected" ]]; then
		echo "Refusing to continue: kubectl context is '${current}'," >&2
		echo "expected '${expected}'. Aborting before any cluster writes." >&2
		exit 1
	fi
	echo "Active kubectl context: ${current}"
}

# workspace_modules — print the disk path of every module in go.work, one per
# line. The repo is a Go workspace, so go tooling runs per module (a repo-root
# `go test ./...` does not work — see docs/development/go-workspaces.md).
workspace_modules() {
	go work edit -json | jq -r '.Use[].DiskPath'
}

# capture_modules ARRAY LISTER — read the module list LISTER prints into ARRAY,
# failing when LISTER fails or lists nothing. Callers go through this:
# `for x in $(LISTER)` and `< <(LISTER)` both discard LISTER's status.
capture_modules() {
	local -n _captured="$1"
	local _listed
	_listed="$("$2")" || {
		echo "ERROR: $2 failed, so there is no module list to work on" >&2
		return 1
	}
	[[ -n "$_listed" ]] || {
		echo "ERROR: $2 listed no modules" >&2
		return 1
	}
	mapfile -t _captured <<<"$_listed"
}

# nonworkspace_modules — print the disk path of every tracked Go module kept OUT
# of go.work, one per line, sorted, vendored trees excluded. Discovered (every
# tracked go.mod minus the go.work members), so a new module is covered with no
# edit here: docs/development/go-workspaces.md § Wiring a new first-party
# module. This is the whole-repo view the tidy flow needs;
# firstparty_nonworkspace_modules is the narrower one.
#
# Impure (queries git and go) and cwd-sensitive: call it with the repo root as
# the working directory. Asserted by scripts/go/go-lint-scope-test.sh.
nonworkspace_modules() {
	local workspace=$'\n' m dir members tracked
	# `|| return`: errexit is off when the caller tests this function's status.
	members="$(workspace_modules)" || return
	tracked="$(git ls-files --cached --others --exclude-standard -- '*go.mod' | sort)" || return
	while IFS= read -r m; do
		workspace+="${m#./}"$'\n'
	done <<<"$members"
	while IFS= read -r m; do
		[[ "$m" == */go.mod ]] || continue
		[[ "$m" == */vendor/* ]] && continue
		dir="${m%/go.mod}"
		[[ "$workspace" == *$'\n'"$dir"$'\n'* ]] && continue
		printf '%s\n' "$dir"
	done <<<"$tracked"
}

# firstparty_nonworkspace_modules — nonworkspace_modules minus `tools/`, which
# pins third-party build tools via blank imports and holds no first-party code.
# Why these stay out of go.work: docs/development/go-workspaces.md § First-party
# Go tooling stays outside the workspace.
#
# go-test.sh, go-lint.sh, go-vulncheck.sh and coverage.sh each run a separate
# GOWORK=off pass over these, because one workspace-wide invocation cannot reach
# a module go.work does not list; coverage.sh gives each a baseline row and floor.
firstparty_nonworkspace_modules() {
	local dir listed
	listed="$(nonworkspace_modules)" || return
	while IFS= read -r dir; do
		[[ -z "$dir" || "$dir" == tools ]] && continue
		printf '%s\n' "$dir"
	done <<<"$listed"
}

# init_throttle — populate THROTTLE_JOBS / THROTTLE_PREFIX from
# scripts/agent/local-throttle.sh: a parallelism cap and a low-priority QoS
# command prefix on an interactive GUI dev shell, both empty on CI/headless/SSH
# (docs/development/testing.md § Resource auto-throttle on GUI dev machines).
# `jobs` and not `fanout-jobs`: THROTTLE_JOBS reaches GOMAXPROCS and
# `golangci-lint -j`, which must stay unset on a runner.
#
# Callers expand THROTTLE_PREFIX UNQUOTED so it word-splits into command + args;
# when empty it disappears entirely.
init_throttle() {
	# shellcheck disable=SC2034  # consumed by the sourcing scripts
	THROTTLE_JOBS="$("$REPO_ROOT/scripts/agent/local-throttle.sh" jobs)"
	# shellcheck disable=SC2034  # consumed by the sourcing scripts
	THROTTLE_PREFIX="$("$REPO_ROOT/scripts/agent/local-throttle.sh" prefix)"
}

# serialize_heavy_build — hold one of N machine-wide slots for the calling
# script's lifetime, so concurrent worktrees/sessions on one dev machine queue
# their heavy phases instead of piling on. Why, how N is chosen, and the flock
# it is built on: docs/development/testing.md § Resource auto-throttle on GUI
# dev machines.
#
# It re-execs the calling script once holding the lock, then proceeds in the
# re-exec'd child. Call it AFTER `cd "$REPO_ROOT"` and sourcing this file,
# passing the script's own "$@":
#
#   serialize_heavy_build "$@"
#
# No-op when there is no lock file (CI/headless/SSH/non-GUI), when perl is
# absent, or when a slot is already held (the sentinel env var), so a locked
# script may invoke other locked scripts without deadlocking on itself. With
# N > 1 the acquire is a non-blocking sweep over the slots plus a 1 s retry,
# since flock cannot block on "any of N". While queued it prints a heartbeat
# every 30 s and a one-line total on acquire, on stderr only.
serialize_heavy_build() {
	[[ -n "${GAG_HEAVY_BUILD_LOCK_HELD:-}" ]] && return 0
	local throttle="$REPO_ROOT/scripts/agent/local-throttle.sh"
	local slots i lock locks=()
	slots="$("$throttle" slots)"
	# Empty (CI/headless/non-GUI) or malformed: run unbounded, as before.
	[[ "$slots" =~ ^[0-9]+$ ]] || return 0
	for (( i = 1; i <= slots; i++ )); do
		lock="$("$throttle" lockfile "$i")"
		[[ -n "$lock" ]] && locks+=("$lock")
	done
	(( ${#locks[@]} > 0 )) || return 0
	command -v perl >/dev/null 2>&1 || return 0
	export GAG_HEAVY_BUILD_LOCK_HELD=1
	# perl takes a slot, runs the script as a child, and exits with its status;
	# the lock fd lives in perl and releases when perl exits, so perl forwards
	# termination signals to the child (RunRelayed.pm) rather than dying without
	# it. Locks that cannot be opened at all degrade to running unserialized
	# rather than failing the build.
	exec perl -I"$REPO_ROOT/scripts/lib" -MRunRelayed -MFcntl=:flock -e '
		my $n = shift @ARGV;
		my @paths = splice(@ARGV, 0, $n);
		my ($fh, $start, $next_report) = (undef, time, 0);
		while (1) {
			my $openable = 0;
			for my $p (@paths) {
				open(my $h, ">", $p) or next;
				$openable++;
				if (flock($h, LOCK_EX|LOCK_NB)) { $fh = $h; last; }
			}
			last if $fh;
			exec @ARGV if !$openable;
			my $queued = time - $start;
			if ($queued >= $next_report) {
				printf STDERR "==> waiting for a heavy-build slot (%d in use, queued %ds)...\n", scalar(@paths), $queued;
				$next_report = $queued + 30;
			}
			select(undef, undef, undef, 1);
		}
		my $queued = time - $start;
		printf STDERR "==> heavy-build slot acquired after %ds queued\n", $queued if $queued >= 5;
		exit run_relayed(@ARGV);
	' "${#locks[@]}" "${locks[@]}" bash "$0" "$@"
}

# release_identity_regexp — print the cosign --certificate-identity-regexp that
# a legitimate release signature must match. Releases are cut by pushing a v*
# tag, so the keyless Fulcio cert records publish.yml running from
# `refs/tags/vX.Y.Z`. The pattern is anchored and TAGS-ONLY: it deliberately
# rejects a signature minted from a branch ref (`refs/heads/...`) — e.g. a
# workflow_dispatch run from a scratch branch that overwrote a released GHCR tag.
# Shared by verify-release.sh (the verifier) and verify-release-test.sh
# (the assertion that the tags-only property holds). Single arg: the
# `owner/repo` slug, default actions-gateway/github-actions-gateway.
release_identity_regexp() {
	local slug="${1:-actions-gateway/github-actions-gateway}"
	printf '^https://github.com/%s/\\.github/workflows/publish\\.yml@refs/tags/v.*$' "$slug"
}

# resolve_release_tag [repo_root] — print the release an adopter is running, as
# `<tag>\t<source>`, or nothing at all when no release exists yet (a fresh fork).
# The caller decides whether that is a skip or an error.
#
# "The release" is the highest stable vX.Y.Z tag: 0.x and any `-rc`/`-alpha`/
# `-beta` suffix are prereleases. hooks/release_version.py, publish.yml and
# pages.yml apply the same test. Tags are read locally first, then off origin,
# since a shallow CI checkout carries none; $GAG_RELEASE_TAG overrides both, for
# exercising a gate against a version that does not exist yet.
resolve_release_tag() {
	local tree="${1:-.}" tag
	if [[ -n "${GAG_RELEASE_TAG:-}" ]]; then
		# shellcheck disable=SC2016 # the source label names the variable, literally
		printf '%s\t%s\n' "$GAG_RELEASE_TAG" '$GAG_RELEASE_TAG'
		return
	fi
	tag="$(git -C "$tree" tag --list 'v*' | _stable_release_tag)"
	if [[ -n "$tag" ]]; then
		printf '%s\tlocal tags\n' "$tag"
		return
	fi
	# No `origin`, or no network, is "cannot tell" rather than an error here.
	tag="$({ git -C "$tree" ls-remote --tags --refs origin 'v*' 2>/dev/null || true; } |
		awk -F/ '{ print $NF }' | _stable_release_tag)"
	[[ -n "$tag" ]] && printf '%s\torigin remote\n' "$tag"
	return 0
}

# _stable_release_tag — filter a stream of tag names to the highest stable one.
_stable_release_tag() {
	awk '/^v[0-9]+\.[0-9]+\.[0-9]+$/ && !/^v0\./' | sort -V | tail -1
}

# resolve_prepared_release [repo_root] — print the release a candidate is being
# cut for, as `vX.Y.Z`, or nothing when no candidate is outstanding: a
# prerelease tag exists for a version with no stable tag yet. Derived from tags
# alone, so nothing declares or clears it.
#
# It lets the docs pin the release they are about to publish before the tag
# (docs/operations/release.md § The bump on `main` does not reach the published
# release). Not folded into resolve_release_tag, whose answer means "the release
# an adopter is running": a candidate is not something anybody runs.
resolve_prepared_release() {
	local tree="${1:-.}" tags newest_pre stable
	tags="$(git -C "$tree" tag --list 'v*')"
	# Highest prerelease of a non-0.x version, by version order.
	newest_pre="$(printf '%s\n' "$tags" |
		awk '/^v[0-9]+\.[0-9]+\.[0-9]+-/ && !/^v0\./' | sort -V | tail -1)"
	[[ -n "$newest_pre" ]] || return 0
	stable="${newest_pre%%-*}"
	# Already released: the candidate is spent and the stable tag is the answer.
	# Herestring, not a pipe: `grep -q` exits on the match, the writer takes
	# SIGPIPE, and under `set -o pipefail` the dead pipeline reads as no-match —
	# so a pipeline falsifies a tag that IS present once the list outgrows the
	# 64 KiB pipe buffer, and only then.
	grep -qxF -- "$stable" <<<"$tags" && return 0
	printf '%s\n' "$stable"
}

# release_pin_exempt_versions_regexp — print the pattern matching a release
# version that appears in the pin-bearing pages on purpose and must not be
# bumped. Currently only v2.0.0, the announced v1alpha1/v2alpha1 removal
# release. The pattern is v-prefixed; chart pins are written without the `v`, so
# a bare `2.0.0` still fails. Shared by the two gates below.
release_pin_exempt_versions_regexp() {
	printf '%s' '^v2\.0\.0$'
}

# release_thirdparty_projects_regexp — print the pattern matching the name a
# THIRD-PARTY version may be attributed to, immediately before the version
# itself, so a pin-bearing page can say which upstream release a measurement was
# taken against without the version reading as a stale GAG pin. Why attribution
# is visible prose, and why the list stays short:
# docs/development/documentation-standards.md § Naming that version on a
# pin-bearing page.
release_thirdparty_projects_regexp() {
	printf '%s' 'ARC|actions-runner-controller'
}

# release_upgrade_source_regexp — print the pattern matching the last release of
# the previous major, which the upgrade pages name in prose for the life of the
# next one as the release an operator upgrades from, and the release several of
# their measurements were taken on. It is skipped only v-prefixed and outside a
# release URL: a chart pin never carries the `v`, and a `releases/tag/` or
# `releases/download/` link names what a reader fetches, so both stay checked.
release_upgrade_source_regexp() {
	printf '%s' 'v1\.10\.0'
}

# release_version_literals FILE — emit one `<line>\t<literal>\t<kind>` record per
# release-version literal in FILE.
#
# `kind` is `semver` for a full X.Y.Z (optionally v-prefixed) or `patchline` for
# the `X.Y.z` shorthand the install callout uses for "newer patch releases".
# A match flanked by a digit — or by a dot followed by a digit — is part of a
# longer dotted run (a four-part version, a dotted-quad address) and is not a
# release version. A line beginning `Measured on kind ` records what was actually
# installed for a measurement, so its versions are skipped: bumping one would
# falsify the record. A version introduced by a third-party project name is that
# project's, not a pin, and is skipped for the same reason — the name has
# to sit immediately before it, so one attributed version on a line leaves every
# other literal there still checked.
#
# Shared by check-release-pins.sh (the working tree) and
# verify-published-docs.sh (the pages that tree published), so both gates see
# the same pin shapes.
release_version_literals() {
	awk -v projects="$(release_thirdparty_projects_regexp)" -v upgrade_source="$(release_upgrade_source_regexp)" '
		function flanked(before, after, after2) {
			if (before ~ /[0-9]/) return 1
			if (before == "." ) return 1
			if (after ~ /[0-9]/) return 1
			if (after == "." && after2 ~ /[0-9]/) return 1
			return 0
		}
		# Everything on the line up to where this token starts, so the test is
		# what the version is attached to rather than what the line mentions.
		# `ARC 0.14.0` and `actions-runner-controller v0.14.0` are attributed;
		# an unrelated pin later on the same line still has GAG text before it.
		function attributed(lead) {
			return lead ~ ("(^|[^A-Za-z0-9-])(" projects ")[[:space:]]+v?$")
		}
		/^Measured on kind / { next }
		{
			rest = $0
			offset = 0
			while (match(rest, /v?[0-9]+\.[0-9]+\.([0-9]+|z)/)) {
				tok = substr(rest, RSTART, RLENGTH)
				start = RSTART + offset
				before = (start > 1) ? substr($0, start - 1, 1) : ""
				end = RSTART + RLENGTH
				after  = substr(rest, end, 1)
				after2 = substr(rest, end + 1, 1)
				offset += end - 1
				rest = substr(rest, end)
				if (flanked(before, after, after2)) continue
				if (attributed(substr($0, 1, start - 1))) continue
				if (tok ~ ("^(" upgrade_source ")$") && substr($0, 1, start - 1) !~ /releases\/(tag|download)\/$/) continue
				printf "%d\t%s\t%s\n", NR, tok, (tok ~ /z$/ ? "patchline" : "semver")
			}
		}
	' "$1"
}

# Placeholder sha256 digest used only to render the Helm chart for scanning
# and validation: production installs pin the image digests, so auditing the
# digest-pinned form reflects the SHIPPED posture. A digest is also REQUIRED
# to render at all — the chart fails closed when any of the four image digests
# (gmc/agc/proxy/wrapper) is empty, and scripts/manifest/manifest-validate.sh
# asserts each rejection. The value must satisfy values.schema.json's
# sha256:[a-f0-9]{64} pattern. Shared by polaris-scan.sh and manifest-validate.sh.
# shellcheck disable=SC2034  # consumed by the sourcing scripts
POLARIS_RENDER_DIGEST="${POLARIS_RENDER_DIGEST:-sha256:1111111111111111111111111111111111111111111111111111111111111111}"

# --set-string flags pinning ALL FOUR image digests, the minimum required to
# render the chart (each of the four fails closed at render when empty).
# Use in place of a single --set-string gmc.image.digest=… whenever a
# render must succeed. shellcheck disable=SC2034 — consumed by sourcing scripts.
# shellcheck disable=SC2034
RENDER_DIGEST_ARGS=(
	--set-string "gmc.image.digest=$POLARIS_RENDER_DIGEST"
	--set-string "agc.image.digest=$POLARIS_RENDER_DIGEST"
	--set-string "proxy.image.digest=$POLARIS_RENDER_DIGEST"
	--set-string "wrapper.image.digest=$POLARIS_RENDER_DIGEST"
)

# The same for charts/oom-reporter, which also refuses to render without the
# namespaces it writes to.
# shellcheck disable=SC2034
OOM_REPORTER_RENDER_ARGS=(
	--set-string "image.digest=$POLARIS_RENDER_DIGEST"
	--set "namespaces={team-a}"
)

# go_retry_transient CMD... — run a go command that fetches modules, re-running
# it up to GO_FETCH_ATTEMPTS (default 3) times, GO_FETCH_RETRY_DELAY seconds
# (default 5) apart, while its stderr carries a dropped HTTP/2 stream from the
# module proxy. Both tidy-check sightings carried that text:
#   gonum.org/v1/gonum@v0.17.0: read "https://proxy.golang.org/...zip": stream error: stream ID 241; INTERNAL_ERROR; received from peer
# A failed fetch rewrites nothing and the commands it wraps are idempotent, so a
# retry is safe; any other failure is deterministic and returns at once.
# Exhausted retries name a network failure, so a gate never reports it as drift.
# Asserted by scripts/go/go-tidy-check-test.sh.
go_retry_transient() {
	local transient_re=': read "https?://[^"]+": stream error: '
	local attempts="${GO_FETCH_ATTEMPTS:-3}" delay="${GO_FETCH_RETRY_DELAY:-5}"
	local attempt=1 rc err_log
	err_log="$(mktemp)"
	while true; do
		rc=0
		"$@" 2>"$err_log" || rc=$?
		cat "$err_log" >&2
		if (( rc == 0 )) || ! grep -Eq "$transient_re" "$err_log"; then
			rm -f "$err_log"
			return "$rc"
		fi
		if (( attempt >= attempts )); then
			rm -f "$err_log"
			echo "" >&2
			echo "ERROR: '$*' failed downloading a module from the proxy $attempts times." >&2
			echo "This is a network failure, not untidy or out-of-sync module files; re-run the job." >&2
			return "$rc"
		fi
		echo "module proxy transport error (attempt $attempt/$attempts); retrying in ${delay}s..." >&2
		sleep "$delay"
		attempt=$((attempt + 1))
	done
}

# devtool_bin DEVTOOLS_DIR PKG — print the path of a build of PKG from the
# devtools module that is current for its sources, building it only when none is.
#
# The binary is named for a hash of every file that build reads, so one that
# exists is current and the call runs no go at all. It is built to a sibling
# and renamed in, so a concurrent caller never execs a partial file.
# DEVTOOL_BIN_DIR overrides where binaries go, so a test can force a build.
# Asserted by scripts/lib/common-test.sh.
devtool_bin() {
	local dir pkg="${2#./}" name out key bin
	dir="$(cd "$1" && pwd -P)"
	out="${DEVTOOL_BIN_DIR:-$(dirname "$dir")/.build}"
	name="${pkg//\//-}"
	key="$(_devtool_source_key "$dir")" || key=''
	if [[ -n "$key" ]]; then
		bin="$out/$name-$key"
		if [[ -x "$bin" ]]; then
			printf '%s\n' "$bin"
			return 0
		fi
	else
		bin="$out/$name"
	fi
	require_cmd go "https://go.dev/dl/"
	mkdir -p "$out"
	if ! (cd "$dir" && GOWORK=off go build -o "$bin.build.$$" "./$pkg"); then
		rm -f "$bin.build.$$"
		return 1
	fi
	mv -f "$bin.build.$$" "$bin"
	# A source edited mid-build would leave the key naming the wrong binary.
	if [[ -n "$key" && "$(_devtool_source_key "$dir" || true)" != "$key" ]]; then
		mv -f "$bin" "$out/$name"
		bin="$out/$name"
	fi
	find "$out" -maxdepth 1 -name "$name-????????????????" ! -name "${bin##*/}" -mmin +60 -delete 2>/dev/null || true
	printf '%s\n' "$bin"
}

# _devtool_source_key DIR — a hash of the module's Go files, outside vendor/,
# and of go.mod, go.sum and vendor/modules.txt, by path and content.
_devtool_source_key() {
	local dir="$1" srcs hashes
	mapfile -t srcs < <(
		{
			find "$dir" -path "$dir/vendor" -prune -o -type f -name '*.go' -print
			find "$dir/go.mod" "$dir/go.sum" "$dir/vendor/modules.txt" -type f 2>/dev/null || true
		} | LC_ALL=C sort
	)
	(( ${#srcs[@]} > 0 )) || return 1
	hashes="$(printf '%s\n' "${srcs[@]}" | git hash-object --stdin-paths)" || return 1
	paste -d ' ' <(printf '%s\n' "$hashes") <(printf '%s\n' "${srcs[@]#"$dir/"}") \
		| git hash-object --stdin | cut -c1-16
}
