#!/usr/bin/env bash
#
# Verify the keyless cosign signatures of a published release: the eight images
# (gmc, agc, proxy, worker, wrapper, build-runner, cache-runner, oomreporter) at the version
# tag, the SPDX SBOM attestation on each image's per-arch manifests (amd64 and
# arm64 both required), the three Helm chart OCI artifacts, and every
# `*.cosign.bundle` blob signature on the GitHub Release.
# Backs `make verify-release VERSION=vX.Y.Z` and `make verify-release-compat`;
# the identity/issuer constraints match what .github/workflows/publish.yml signs
# with. See docs/operations/release.md.
#
# Needs docker (buildx imagetools, to resolve per-arch digests), gh and jq.
#
# Usage: scripts/release/verify-release.sh vX.Y.Z
#
# Env:
#   COSIGN  Path to the cosign binary (default .build/cosign at the repo root —
#           download the pinned version with `make cosign`).
#   COSIGN_TIMEOUT  Seconds one signature check or index lookup may take
#           (default 180). cosign's own --timeout does not bound the registry
#           credential lookup: a hung Docker credential helper stalled v2.5.2
#           past its 3m default (measured 2026-10-26). The first timeout ends
#           the run, because every later check goes through the same helper.
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
cd "$REPO_ROOT"
# shellcheck source=scripts/lib/common.sh
source "$REPO_ROOT/scripts/lib/common.sh"

VERSION="${1:-}"
if [[ -z "$VERSION" ]]; then
	echo "usage: $0 vX.Y.Z   (or: make verify-release VERSION=vX.Y.Z)" >&2
	exit 2
fi

COSIGN="${COSIGN:-$REPO_ROOT/.build/cosign}"
if [[ ! -x "$COSIGN" ]]; then
	echo "cosign not found at $COSIGN — download it with: make cosign" >&2
	exit 1
fi

repo="ghcr.io/actions-gateway"
RELEASE_REPO="${RELEASE_REPO:-actions-gateway/github-actions-gateway}"
# Tags-only signing identity. The pattern lives in common.sh so
# verify-release-test.sh can assert the tags-only property holds; publish.yml
# refuses to run from a non-tag ref as the first defense, this is the second.
id_re="$(release_identity_regexp)"
issuer='https://token.actions.githubusercontent.com'
chart_ver="${VERSION#v}"
COSIGN_TIMEOUT="${COSIGN_TIMEOUT:-180}"
timed_out=0

# kill_tree PID — SIGKILL PID and every process descended from it. The docker
# CLI forwards SIGTERM to its buildx plugin and waits on it, so a TERM leaves
# both blocked on a hung credential helper; KILL cannot be caught. The tree is
# read before any kill, while the descendants still have PID as an ancestor.
kill_tree() {
	local pids
	pids="$(ps -A -o pid= -o ppid= | awk -v root="$1" '
		{ parent[$1] = $2 }
		END {
			for (p in parent) {
				q = p
				while (q != root && q in parent && q > 1) q = parent[q]
				if (q == root) print p
			}
		}')"
	# shellcheck disable=SC2086 # one PID per word
	kill -KILL $pids 2>/dev/null || true
}

# bounded OUT ERR CMD... — run CMD with stdout to OUT and stderr to ERR, killing
# its process tree after COSIGN_TIMEOUT seconds; returns CMD's status, or 124 if
# it was killed. Files rather than $(...): a killed process's pipe would hold
# a command substitution open until every holder exits.
bounded() {
	local out="$1" err="$2" pid waited=0
	shift 2
	"$@" >"$out" 2>"$err" &
	pid=$!
	# Polled in tenths of a second, so a fast check is not billed a whole one.
	while kill -0 "$pid" 2>/dev/null; do
		if ((waited >= COSIGN_TIMEOUT * 10)); then
			kill_tree "$pid"
			wait "$pid" 2>/dev/null || true
			timed_out=1
			return 124
		fi
		sleep 0.1
		waited=$((waited + 1))
	done
	wait "$pid"
}

# fail_verification — print the operator's next step and exit 1.
fail_verification() {
	# A fresh DOCKER_CONFIG drops the credential helper, and the plugin link keeps
	# buildx, which Docker Desktop installs only under ~/.docker/cli-plugins.
	# shellcheck disable=SC2016 # printed for the operator to run
	local retry='export DOCKER_CONFIG=$(mktemp -d); ln -s ~/.docker/cli-plugins "$DOCKER_CONFIG/cli-plugins"'
	if ((timed_out)); then
		echo "a registry lookup or signature check exceeded ${COSIGN_TIMEOUT}s; a hung Docker credential helper does this, so the remaining checks were skipped" >&2
	fi
	echo "signature verification FAILED; if local docker creds are misconfigured, re-run the same target after: $retry" >&2
	exit 1
}

# check SUBCOMMAND ARGS... — run one cosign verification with the identity and
# issuer constraints and print OK/FAIL/TIMEOUT; returns non-zero unless cosign
# verified it, and ends the run on a timeout.
check() {
	local sub="$1" status=0 format=()
	shift
	# Images are signed in the v2 format. Without the flag, cosign v3 verifies the
	# provenance referrer instead, which v3.1.6 rejects as not a signature.
	if [[ "$sub" != verify-blob ]]; then format=(--new-bundle-format=false); fi
	bounded /dev/null /dev/null "$COSIGN" "$sub" "${format[@]}" --certificate-identity-regexp "$id_re" \
		--certificate-oidc-issuer "$issuer" "$@" || status=$?
	case "$status" in
		0) echo OK ;;
		124) echo TIMEOUT; fail_verification ;;
		*) echo FAIL; return 1 ;;
	esac
}

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

rc=0
for img in gmc agc proxy worker wrapper build-runner cache-runner oomreporter; do
	printf '==> %-28s %s ... ' "$img" "$VERSION"
	check verify "$repo/$img:$VERSION" || rc=1
	# SBOMs are attested per arch (publish.yml), so the index carries none. The
	# index lookup calls the same credential helper cosign does, so it gets the
	# same deadline. Unknown-platform entries are attestation manifests.
	lookup=0
	bounded "$work/index.json" "$work/index.err" docker buildx imagetools inspect "$repo/$img:$VERSION" --raw || lookup=$?
	if ((lookup == 124)); then
		printf '==> %-28s %s ... TIMEOUT (resolving per-arch manifests)\n' "$img sbom" "$VERSION"
		fail_verification
	fi
	arches=""
	if ((lookup == 0)); then
		arches="$(jq -r '.manifests[] | select(.platform.os != "unknown") | "\(.platform.architecture) \(.digest)"' \
			"$work/index.json" 2>/dev/null)" || arches=""
	fi
	if [[ -z "$arches" ]]; then
		why="$(head -n 1 "$work/index.err")"
		printf '==> %-28s %s ... FAIL (no per-arch manifests resolved%s)\n' "$img sbom" "$VERSION" "${why:+: $why}"
		rc=1
		continue
	fi
	for want in amd64 arm64; do
		if [[ $'\n'"$arches" != *$'\n'"$want "* ]]; then
			printf '==> %-28s %s ... FAIL (index has no linux/%s manifest)\n' "$img sbom $want" "$VERSION" "$want"
			rc=1
		fi
	done
	while read -r arch digest; do
		printf '==> %-28s %s ... ' "$img sbom $arch" "$VERSION"
		check verify-attestation --type spdxjson "$repo/$img@$digest" || rc=1
	done <<< "$arches"
done
printf '==> %-28s %s ... ' "chart" "$chart_ver"
check verify "$repo/charts/actions-gateway:$chart_ver" || rc=1
printf '==> %-28s %s ... ' "crds-v2 chart" "$chart_ver"
check verify "$repo/charts/actions-gateway-crds-v2:$chart_ver" || rc=1
printf '==> %-28s %s ... ' "oom-reporter chart" "$chart_ver"
check verify "$repo/charts/oom-reporter:$chart_ver" || rc=1

# Every blob signature on the Release: the v2 CRD manifest always, and the
# gag-migrate SHA256SUMS while that asset ships. Each bundle signs the asset
# named by dropping its .cosign.bundle suffix.
blob_dir="$work/blobs"
mkdir -p "$blob_dir"
bundles=()
if ! gh release view "$VERSION" --repo "$RELEASE_REPO" --json assets \
	--jq '.assets[].name | select(endswith(".cosign.bundle"))' >"$work/bundles" 2>"$work/gh.err"; then
	printf '==> %-28s %s ... FAIL (gh release view: %s)\n' "release assets" "$VERSION" "$(head -n 1 "$work/gh.err")"
	rc=1
else
	mapfile -t bundles <"$work/bundles"
	if [[ " ${bundles[*]} " != *" actions-gateway-crds-v2.yaml.cosign.bundle "* ]]; then
		printf '==> %-28s %s ... FAIL (no actions-gateway-crds-v2.yaml.cosign.bundle on the release)\n' "crds-v2 manifest" "$VERSION"
		rc=1
	fi
fi
for bundle in "${bundles[@]}"; do
	subject="${bundle%.cosign.bundle}"
	printf '==> %-28s %s ... ' "$subject" "$VERSION"
	if ! gh release download "$VERSION" --repo "$RELEASE_REPO" --dir "$blob_dir" \
		--pattern "$bundle" --pattern "$subject" --clobber >/dev/null 2>&1; then
		echo "FAIL (download)"
		rc=1
		continue
	fi
	check verify-blob --bundle "$blob_dir/$bundle" "$blob_dir/$subject" || rc=1
done

if [[ "$rc" -ne 0 ]]; then
	fail_verification
fi
echo "all signatures verified for $VERSION"
