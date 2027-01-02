#!/usr/bin/env bash
#
# Unit tests for the two shell sources of updatecli.d/dogfood-e2e-runner.yaml:
# latest-kubectl-patch.sh, with a stubbed curl, and next-e2e-runner-tag.sh, over
# a fixture tree. Runs under `make check` (via `make scripts-test`).
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
# shellcheck source=scripts/lib/common.sh
source "$REPO_ROOT/scripts/lib/common.sh"
KUBECTL="$REPO_ROOT/scripts/updatecli/latest-kubectl-patch.sh"
TAG="$REPO_ROOT/scripts/updatecli/next-e2e-runner-tag.sh"

F="$REPO_ROOT/tmp/e2e-runner-sources-test.$$"
mkdir -p "$F/bin" "$F/scripts/dogfood/e2e-runner" "$F/deploy/dogfood-e2e/overlays/"{dind,kata,rootless-buildkit,rootless-dind}
trap 'rm -rf "$F"' EXIT INT TERM
cd "$F"

fails=0
pass() { printf 'ok   %s\n' "$1"; }
fail() {
	printf 'FAIL %s: %s\n' "$1" "$2" >&2
	fails=$((fails + 1))
}

# expect_prints NAME WANT CMD... — CMD exits 0 and prints exactly WANT. The END
# marker keeps a trailing newline, which would land inside the pin, visible.
expect_prints() {
	local name="$1" want="$2" got status=0
	shift 2
	got="$("$@" && printf 'END')" || status=$?
	die_if_killed "$name" "$status"
	if [[ "$got" == "${want}END" ]]; then
		pass "$name"
	else
		fail "$name" "exit $status, want=[${want}END] got=[$got]"
	fi
}

# expect_refuses NAME MESSAGE CMD... — CMD fails, says MESSAGE on stderr, and
# prints nothing on stdout that updatecli could write into a pin.
expect_refuses() {
	local name="$1" message="$2" out status=0
	shift 2
	out="$("$@" 2>"$F/stderr")" || status=$?
	die_if_killed "$name" "$status"
	if ((status != 0)) && [[ -z "$out" ]] && grep -qF -- "$message" "$F/stderr"; then
		pass "$name"
	else
		fail "$name" "exit $status, stdout=[$out] stderr=[$(<"$F/stderr")]"
	fi
}

# --- latest-kubectl-patch.sh -------------------------------------------------

cat >"$F/bin/curl" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
[[ -z "${CURL_FAILS:-}" ]] || { echo "stub curl: transport failure" >&2; exit 22; }
case "${*: -1}" in
	https://dl.k8s.io/release/stable-1.35.txt) printf 'v1.35.12' ;;
	https://dl.k8s.io/release/stable-1.36.txt) printf 'v1.37.0' ;;
	https://dl.k8s.io/release/stable-1.34.txt) ;;
	*) echo "stub curl: unexpected URL: ${*: -1}" >&2; exit 22 ;;
esac
STUB
chmod +x "$F/bin/curl"
export PATH="$F/bin:$PATH"

expect_prints 'kubectl: prints the newest patch of the minor' v1.35.12 "$KUBECTL" 1.35
expect_refuses 'kubectl: refuses an answer from another minor' 'got: v1.37.0' "$KUBECTL" 1.36
expect_refuses 'kubectl: refuses an empty answer' 'got: nothing' "$KUBECTL" 1.34
expect_refuses 'kubectl: refuses a full version as the minor' 'not a Kubernetes minor' "$KUBECTL" 1.35.5
CURL_FAILS=1 expect_refuses 'kubectl: fails when the download does' 'transport failure' "$KUBECTL" 1.35

# --- next-e2e-runner-tag.sh --------------------------------------------------

# tree DIND_TAG KATA_TAG [ROOTLESS_TAG=KATA_TAG] — the files the script reads, on Helm v4.3.1 and
# kubectl v1.35.0.
tree() {
	printf '# ARG HELM_VERSION=v9.9.9\nFROM base:1-1\nARG HELM_VERSION=v4.3.1\nARG KUBECTL_VERSION=v1.35.0\n' \
		>scripts/dogfood/e2e-runner/Dockerfile
	printf '      # ghcr.io/actions-gateway/dogfood-e2e-runner:9.9.9-9\n        value: ghcr.io/actions-gateway/dogfood-e2e-runner:%s\n' "$1" \
		>deploy/dogfood-e2e/overlays/dind/kustomization.yaml
	printf '        value: ghcr.io/actions-gateway/dogfood-e2e-runner:%s\n' "$2" \
		>deploy/dogfood-e2e/overlays/kata/kustomization.yaml
	printf '        value: ghcr.io/actions-gateway/dogfood-e2e-runner:%s\n' "${3:-$2}" \
		>deploy/dogfood-e2e/overlays/rootless-buildkit/kustomization.yaml
	cp deploy/dogfood-e2e/overlays/{rootless-buildkit,rootless-dind}/kustomization.yaml
}

tree 2.400.0-19 2.400.0-19
expect_prints 'tag: unchanged when neither pin moves' 2.400.0-19 "$TAG" v4.3.1 v1.35.0
expect_prints 'tag: raised when Helm moves' 2.400.0-20 "$TAG" v4.3.3 v1.35.0
expect_prints 'tag: raised when kubectl moves' 2.400.0-20 "$TAG" v4.3.1 v1.35.12
expect_prints 'tag: raised once when both move' 2.400.0-20 "$TAG" v4.3.3 v1.35.12
expect_refuses 'tag: needs both versions' 'usage:' "$TAG" v4.3.3

tree 2.400.0-1 2.400.0-2
expect_refuses 'tag: refuses overlays that disagree' 'different tags' "$TAG" v4.3.3 v1.35.0
tree 2.400.0-1 2.400.0-1 2.400.0-2
expect_refuses 'tag: refuses a third overlay that disagrees' 'rootless-buildkit 2.400.0-2' "$TAG" v4.3.3 v1.35.0
tree latest latest
expect_refuses 'tag: refuses a tag it cannot raise' 'not a tag of the form' "$TAG" v4.3.3 v1.35.0
tree 2.400.0-1 2.400.0-1
printf 'FROM base:1-1\n' >scripts/dogfood/e2e-runner/Dockerfile
expect_refuses 'tag: refuses a Dockerfile without the pins' 'expected one ARG HELM_VERSION=' "$TAG" v4.3.3 v1.35.0
tree 2.400.0-1 2.400.0-1
printf 'ARG HELM_VERSION=v4.3.3\n' >>scripts/dogfood/e2e-runner/Dockerfile
expect_refuses 'tag: refuses a pin set twice' 'expected one ARG HELM_VERSION=' "$TAG" v4.3.3 v1.35.0

if ((fails)); then
	printf '\n%d test(s) failed\n' "$fails" >&2
	exit 1
fi
printf '\nall e2e-runner source tests passed\n'
