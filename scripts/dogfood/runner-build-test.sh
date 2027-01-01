#!/usr/bin/env bash
# runner-build-test.sh — drives runner-build.sh in a throwaway repo against a
# stubbed docker that serves a fake registry. Runs under `make scripts-test`.
set -euo pipefail
shopt -s inherit_errexit

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SOURCE_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"

pass=0
fail=0
ok() { printf '[runner-build-test] ok   %s\n' "$1"; pass=$((pass + 1)); }
bad() { printf '[runner-build-test] FAIL %s\n' "$1" >&2; fail=$((fail + 1)); }

WORK="$(mktemp -d)"
trap 'rm -rf "${WORK}"' EXIT
BIN="${WORK}/bin"
mkdir -p "${BIN}"

# The registry is a directory: one file per published ref, named with / and :
# replaced, holding the JSON `imagetools inspect` returns. `push` copies the
# built image there, and every build and push is logged.
cat >"${BIN}/docker" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
key() { tr '/:' '__' <<<"$1"; }
case "$1 ${2:-}" in
	"buildx imagetools")
		[[ -z "${STUB_OUTAGE:-}" ]] || { echo "ERROR: unexpected status: 503 Service Unavailable" >&2; exit 1; }
		[[ -z "${STUB_DAMAGED:-}" ]] || { echo "ERROR: could not fetch content descriptor sha256:abc (application/vnd.oci.image.config.v1+json) from remote: not found" >&2; exit 1; }
		f="${STUB_DIR}/registry/$(key "$4")"
		[[ -f "$f" ]] || { echo "ERROR: $4: not found" >&2; exit 1; }
		cat "$f"
		;;
	"buildx build")
		labels='{}'
		while (($#)); do
			case "$1" in
				--label) labels="$(jq -c --arg k "${2%%=*}" --arg v "${2#*=}" '.[$k]=$v' <<<"${labels}")"; shift ;;
				--tag) ref="$2"; shift ;;
			esac
			shift
		done
		echo "build ${ref}" >>"${STUB_DIR}/log"
		jq -nc --argjson l "${labels}" '{config: {Labels: $l}}' >"${STUB_DIR}/local/$(key "${ref}")"
		;;
	"run "*) printf 'INFO starting\n%s\n' "${STUB_VERSION:-2.400.0}" ;;
	"push "*)
		echo "push $2" >>"${STUB_DIR}/log"
		cp "${STUB_DIR}/local/$(key "$2")" "${STUB_DIR}/registry/$(key "$2")"
		;;
	*) echo "unexpected docker $*" >&2; exit 64 ;;
esac
STUB
chmod +x "${BIN}/docker"

# fixture — a fresh repo with both images on runner 2.400.0, and an empty registry.
fixture() {
	R="${WORK}/repo"
	rm -rf "${R}" "${WORK}/stub"
	mkdir -p "${WORK}/stub/registry" "${WORK}/stub/local" "${R}/scripts/lib" \
		"${R}/scripts/dogfood/runner" "${R}/scripts/dogfood/e2e-runner" \
		"${R}/deploy/dogfood-e2e/overlays/dind" "${R}/deploy/dogfood-e2e/overlays/kata"
	git -C "${R}" init -q
	cp "${SOURCE_ROOT}/scripts/lib/common.sh" "${R}/scripts/lib/"
	cp "${SCRIPT_DIR}/runner-build.sh" "${R}/scripts/dogfood/"
	printf '# a comment\nFROM ghcr.io/actions/actions-runner:2.400.0@sha256:abc\nRUN base\n' >"${R}/scripts/dogfood/runner/Dockerfile"
	printf 'FROM ghcr.io/actions-gateway/dogfood-runner:2.400.0-1\nRUN e2e\n' >"${R}/scripts/dogfood/e2e-runner/Dockerfile"
	local v
	for v in dind kata; do
		printf '        value: ghcr.io/actions-gateway/dogfood-e2e-runner:2.400.0-1\n' >"${R}/deploy/dogfood-e2e/overlays/${v}/kustomization.yaml"
	done
}

# run MODE — sets OUT and RC, and LOG to the builds and pushes it made.
run() {
	: >"${WORK}/stub/log"
	RC=0
	OUT="$(cd "${R}" && PATH="${BIN}:${PATH}" STUB_DIR="${WORK}/stub" bash scripts/dogfood/runner-build.sh "$1" 2>&1)" || RC=$?
	LOG="$(<"${WORK}/stub/log")"
}

expect_ok() {
	if ((RC == 0)) && [[ "${LOG}" == "$2" ]]; then ok "$1"; else bad "$1 (rc=${RC}, log: ${LOG}, out: ${OUT})"; fi
}

# expect_refused NAME TEXT — fails saying TEXT, having built and pushed nothing.
expect_refused() {
	if ((RC != 0)) && [[ "${OUT}" == *"$2"* && -z "${LOG}" ]]; then ok "$1"; else bad "$1 (rc=${RC}, log: ${LOG}, out: ${OUT})"; fi
}

BASE="ghcr.io/actions-gateway/dogfood-runner:2.400.0-1"
E2E="ghcr.io/actions-gateway/dogfood-e2e-runner:2.400.0-1"
BOTH="build ${BASE}"$'\n'"push ${BASE}"$'\n'"build ${E2E}"$'\n'"push ${E2E}"

fixture
run check
expect_ok "check passes on unpublished tags and builds nothing" ""
run build
expect_ok "build builds both and pushes neither" "build ${BASE}"$'\n'"build ${E2E}"
run publish
expect_ok "publish pushes both absent tags, base first" "${BOTH}"
run publish
expect_ok "publish again pushes nothing" ""

echo '# another comment' >>"${R}/scripts/dogfood/runner/Dockerfile"
run publish
expect_ok "a comment edit keeps its tag" ""

echo 'RUN more' >>"${R}/scripts/dogfood/e2e-runner/Dockerfile"
run check
expect_refused "check refuses an edit under a published tag" "already published from a different Dockerfile"
run publish
expect_refused "publish refuses it too" "already published from a different Dockerfile"

sed -i.bak 's/:2.400.0-1/:2.400.0-2/' "${R}"/deploy/dogfood-e2e/overlays/*/kustomization.yaml
run publish
expect_ok "a new e2e tag publishes that image alone" "build ${E2E%-1}-2"$'\n'"push ${E2E%-1}-2"

fixture
run publish
rm "${WORK}/stub/registry/ghcr.io_actions-gateway_dogfood-e2e-runner_2.400.0-1"
run publish
expect_ok "a rerun after a partial publish finishes it" "build ${E2E}"$'\n'"push ${E2E}"

fixture
echo '{"config":{"Labels":{"other":"x"}}}' >"${WORK}/stub/registry/ghcr.io_actions-gateway_dogfood-runner_2.400.0-1"
run publish
expect_refused "a published image without the label is never overwritten" "unlabelled"
echo '{"config":{}}' >"${WORK}/stub/registry/ghcr.io_actions-gateway_dogfood-runner_2.400.0-1"
run publish
expect_refused "nor is one with no labels at all" "unlabelled"

fixture
export STUB_OUTAGE=1
run publish
expect_refused "a registry outage is not read as an absent tag" "could not look up"
unset STUB_OUTAGE
export STUB_DAMAGED=1
run publish
expect_refused "nor is a published tag whose contents are missing" "could not look up"
unset STUB_DAMAGED

fixture
sed -i.bak 's/:2.400.0@/:2.401.0@/' "${R}/scripts/dogfood/runner/Dockerfile"
run check
expect_refused "a base runner bump alone is refused" "builds on dogfood-runner:2.400.0-1"
sed -i.bak 's/:2.400.0-1/:2.401.0-1/' "${R}/scripts/dogfood/e2e-runner/Dockerfile"
run check
expect_refused "and with only the e2e Dockerfile moved" "pin dogfood-e2e-runner:2.400.0-1"

fixture
sed -i.bak 's/:2.400.0-1/:2.400.0-2/' "${R}/deploy/dogfood-e2e/overlays/kata/kustomization.yaml"
run check
expect_refused "overlays on different tags are refused" "another file names"
: >"${R}/deploy/dogfood-e2e/overlays/kata/kustomization.yaml"
run check
expect_refused "an overlay naming no tag is refused" "expected one"

fixture
export STUB_VERSION=2.399.0
run publish
if ((RC != 0)) && [[ "${OUT}" == *"does not report runner 2.400.0"* && "${LOG}" != *push* ]]; then
	ok "an image reporting another runner version is not pushed"
else
	bad "an image reporting another runner version is not pushed (rc=${RC}, log: ${LOG})"
fi
unset STUB_VERSION

fixture
run ""
expect_refused "no mode is a usage error" "usage:"

printf '[runner-build-test] %d passed, %d failed\n' "${pass}" "${fail}"
((fail == 0))
