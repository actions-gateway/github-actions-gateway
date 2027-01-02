#!/usr/bin/env bash
#
# Tests for scripts/manifest/check-registry-mirror-wiring.py — the gate holding
# the mirror instances, their Services and the tenant's wiring ConfigMap to one
# endpoint set.
#
# Every drift class is asserted, not only the happy path: the real tree is in
# step, so "it passes" cannot tell a working gate from one that stopped firing.
# An endpoint named in one file and not the others leaves a client pointed at a
# mirror that does not exist, and on the Kata lane that is a booked dogfood
# session spent watching the suite die at pull time. Each case mutates a copy of
# the real files, never a hand-written fixture, so the shape under test is the
# one the repo ships.
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
# shellcheck source=scripts/lib/common.sh
source "$REPO_ROOT/scripts/lib/common.sh"
CHECKER="${REPO_ROOT}/scripts/manifest/check-registry-mirror-wiring.py"

DEPLOYMENTS=deploy/registry-mirror/base/deployment.yaml
SERVICES=deploy/registry-mirror/base/service.yaml
WIRING=deploy/dogfood-e2e/base/mirror-wiring.yaml
BASE=deploy/dogfood-e2e/base/kustomization.yaml
KATA=deploy/dogfood-e2e/overlays/kata/kustomization.yaml
DIND=deploy/dogfood-e2e/overlays/dind/kustomization.yaml
ROOTLESS_DIND=deploy/dogfood-e2e/overlays/rootless-dind/kustomization.yaml
BUILDKIT=deploy/dogfood-e2e/overlays/rootless-buildkit/kustomization.yaml

WORKDIR="$(mktemp -d)"
trap 'rm -rf "${WORKDIR}"' EXIT

fails=0
out=""
rc=0

# fixture — a fresh copy of the files the gate reads under a throwaway root,
# printed. The whole e2e tree and the template library come along, because the
# render half runs `kubectl kustomize` over each overlay and its bases.
fixture() {
	local root="${WORKDIR}/case.$$.${RANDOM}" f
	for f in "${DEPLOYMENTS}" "${SERVICES}"; do
		mkdir -p "${root}/$(dirname "${f}")"
		cp "${REPO_ROOT}/${f}" "${root}/${f}"
	done
	cp -R "${REPO_ROOT}/deploy/dogfood-e2e" "${REPO_ROOT}/deploy/templates" \
		"${REPO_ROOT}/deploy/node-profiles" "${root}/deploy/"
	printf '%s' "${root}"
}

have_kubectl=0
command -v kubectl >/dev/null 2>&1 && have_kubectl=1

# mutate FILE PY — apply a python replace program to FILE in place; the program
# sees the text as `s` and must assign the result back to it.
mutate() {
	python3 -c "import sys; p = sys.argv[1]; s = open(p).read(); exec(sys.argv[2]); open(p, 'w').write(s)" "$1" "$2"
}

# run_checker ROOT — run the gate against a fixture root, capturing rc and output.
run_checker() {
	rc=0
	out="$( (cd "$1" && python3 "${CHECKER}") 2>&1 )" || rc=$?
}

expect() {
	local name="$1" want_rc="$2" needle="$3"
	die_if_killed "$name" "$rc" "$want_rc"
	if [[ "${rc}" != "${want_rc}" ]]; then
		echo "FAIL ${name}: want rc ${want_rc}, got ${rc}" >&2
		echo "     output: ${out}" >&2
		fails=$((fails + 1))
		return
	fi
	if [[ -n "${needle}" && "${out}" != *"${needle}"* ]]; then
		echo "FAIL ${name}: '${needle}' not in output" >&2
		echo "     output: ${out}" >&2
		fails=$((fails + 1))
		return
	fi
	echo "ok   ${name}"
}

# --- the tree as shipped -----------------------------------------------------

root="$(fixture)"
run_checker "${root}"
expect 'the shipped tree is consistent' 0 'consistent over 5 upstreams and 4 overlays'

# --- buildkitd's copy of the endpoints ----------------------------------------

root="$(fixture)"
mutate "${root}/${WIRING}" 's = s.replace("""    [registry."mirror-gcr-io.gag-registry-mirror.svc.cluster.local:5000"]\n      http = true\n""", "")'
run_checker "${root}"
expect 'a mirror buildkitd would dial over TLS fails' 1 'mirror-gcr-io.gag-registry-mirror.svc.cluster.local:5000"] is absent'

root="$(fixture)"
mutate "${root}/${WIRING}" 's = s.replace("""mirrors = ["mirror-quay-io.""", """mirrors = ["mirror-gcr-io.""")'
run_checker "${root}"
expect 'a buildkitd.toml upstream on the wrong mirror fails' 1 'buildkitd.toml [registry."quay.io"]'

root="$(fixture)"
mutate "${root}/${BUILDKIT}" 's = s.replace("mountPath: /home/user/.config/buildkit/buildkitd.toml", "mountPath: /etc/buildkit/buildkitd.toml")'
run_checker "${root}"
expect 'buildkitd.toml mounted where rootless buildkitd does not read it fails' 1 'so buildkitd pulls direct'

# --- an upstream gained on one side only -------------------------------------
#
# The drift the gate exists for: a sixth mirror instance whose pulls nothing
# points at, and its mirror image, a map entry with no instance behind it.

root="$(fixture)"
python3 - "${root}/${WIRING}" <<'PY'
import re, sys
p = sys.argv[1]
s = open(p).read()
# Drop gcr.io from the ref-rewrite map alone: an instance exists, and the half
# of the wiring that redirects its non-Hub pulls forgot it.
s = re.sub(r"\n *gcr\.io=\S+", "", s)
open(p, "w").write(s)
PY
run_checker "${root}"
expect 'an instance missing from the map fails' 1 'gcr.io: served by a mirror instance but absent'

root="$(fixture)"
python3 - "${root}/${WIRING}" <<'PY'
import sys
p = sys.argv[1]
s = open(p).read()
s = s.replace(
    "    gcr.io=mirror-gcr-io.gag-registry-mirror.svc.cluster.local:5000",
    "    gcr.io=mirror-gcr-io.gag-registry-mirror.svc.cluster.local:5000\n"
    "    example.com=mirror-example-com.gag-registry-mirror.svc.cluster.local:5000",
)
open(p, "w").write(s)
PY
run_checker "${root}"
expect 'a map entry with no instance fails' 1 'example.com: named in the ConfigMap'

# --- an endpoint that points at the wrong place ------------------------------

root="$(fixture)"
python3 - "${root}/${WIRING}" <<'PY'
import sys
p = sys.argv[1]
s = open(p).read()
s = s.replace("quay.io=mirror-quay-io.gag-registry-mirror",
              "quay.io=mirror-quay-io.gag-dogfood-e2e")
open(p, "w").write(s)
PY
run_checker "${root}"
expect 'a wrong namespace in an endpoint fails' 1 'quay.io: the map points at'

# --- the instance/upstream pairing itself ------------------------------------
#
# Read from REGISTRY_PROXY_REMOTEURL rather than from the name, so an instance
# proxying the wrong upstream is caught here instead of at pull time.

root="$(fixture)"
python3 - "${root}/${DEPLOYMENTS}" <<'PY'
import sys
p = sys.argv[1]
s = open(p).read()
s = s.replace("value: https://quay.io", "value: https://gcr.io", 1)
open(p, "w").write(s)
PY
run_checker "${root}"
expect 'an instance proxying the wrong upstream fails' 1 'must be named mirror-gcr-io'

# --- the daemon.json half ----------------------------------------------------

root="$(fixture)"
python3 - "${root}/${WIRING}" <<'PY'
import re, sys
p = sys.argv[1]
s = open(p).read()
s = re.sub(r'\n *"mirror-registry-k8s-io\.[^"]+",', "", s)
open(p, "w").write(s)
PY
run_checker "${root}"
expect 'an endpoint missing from insecure-registries fails' 1 'insecure-registries must list every mirror endpoint'

root="$(fixture)"
python3 - "${root}/${WIRING}" <<'PY'
import sys
p = sys.argv[1]
s = open(p).read()
s = s.replace('"http://mirror-docker-io.gag-registry-mirror.svc.cluster.local:5000"',
              '"http://mirror-ghcr-io.gag-registry-mirror.svc.cluster.local:5000"')
open(p, "w").write(s)
PY
run_checker "${root}"
expect 'daemon.json mirroring the wrong registry fails' 1 'must name the docker.io instance and only it'

# --- a Service and its Deployment ---------------------------------------------

root="$(fixture)"
python3 - "${root}/${SERVICES}" <<'PY'
import sys
p = sys.argv[1]
s = open(p).read()
s = s.replace("  name: mirror-gcr-io\n", "  name: mirror-gcr-iox\n", 1)
open(p, "w").write(s)
PY
run_checker "${root}"
expect 'an instance with no Service fails' 1 'mirror-gcr-io: a Deployment with no Service'

# --- each overlay reaches the wiring ------------------------------------------
#
# The ConfigMap is shared, so it can be right while an overlay never mounts it:
# that overlay renders clean and its worker pulls direct.

root="$(fixture)"
mutate "${root}/${DIND}" 's = s.replace("mountPath: /etc/docker/daemon.json", "mountPath: /etc/docker/other.json")'
run_checker "${root}"
expect 'an overlay that does not mount daemon.json fails' 1 "${DIND}: nothing mounts /etc/docker/daemon.json"

root="$(fixture)"
mutate "${root}/${ROOTLESS_DIND}" 's = s.replace("mountPath: /home/rootless/.config/docker/daemon.json", "mountPath: /etc/docker/daemon.json")'
run_checker "${root}"
expect 'daemon.json mounted where a rootless dockerd does not read it fails' 1 "${ROOTLESS_DIND}: nothing mounts /home/rootless/.config/docker/daemon.json"

root="$(fixture)"
mutate "${root}/${KATA}" 's = s.replace("key: registry-mirrors", "key: registry-mirror")'
run_checker "${root}"
expect 'an overlay without the REGISTRY_MIRRORS env fails' 1 "${KATA}: no REGISTRY_MIRRORS env"

root="$(fixture)"
mutate "${root}/${DIND}" 's = s.replace("- key: daemon.json", "- key: daemon.jsn")'
run_checker "${root}"
expect 'an overlay projecting the wrong key fails' 1 "${DIND}: no volume projecting daemon.json"

root="$(fixture)"
mutate "${root}/${BASE}" 's = s.replace("  - mirror-wiring.yaml\n", "")'
run_checker "${root}"
expect 'a base without the ConfigMap fails' 1 'does not list mirror-wiring.yaml'

# The posture marker, in both directions: absent on DinD fails every run of the
# egress battery there, and present on Kata skips the battery that proves Kata.

root="$(fixture)"
mutate "${root}/${DIND}" 's = s.replace("value: open", "value: closed")'
run_checker "${root}"
expect 'DinD without the open posture fails' 1 "${DIND}: E2E_EGRESS_POSTURE must be ['open']"

root="$(fixture)"
mutate "${root}/${KATA}" 's = s.replace("              key: registry-mirrors\n", "              key: registry-mirrors\n      - op: add\n        path: /spec/podTemplate/spec/containers/0/env/-\n        value:\n          name: E2E_EGRESS_POSTURE\n          value: open\n", 1)'
run_checker "${root}"
expect 'Kata carrying the open posture fails' 1 "${KATA}: E2E_EGRESS_POSTURE must be absent"

# --- the render half -----------------------------------------------------------
#
# The source checks read one file in block style. These are opt-outs they pass
# and the render does not: a flow-style entry in the Kata overlay, and the marker
# set in the shipped template rather than the overlay. Either one leaves the Kata
# runner skipping the egress battery.

if ((have_kubectl)); then
	root="$(fixture)"
	mutate "${root}/${KATA}" 's = s.replace("              key: registry-mirrors\n", "              key: registry-mirrors\n      - op: add\n        path: /spec/podTemplate/spec/containers/0/env/-\n        value: {name: E2E_EGRESS_POSTURE, value: open}\n", 1)'
	run_checker "${root}"
	expect 'a flow-style opt-out on Kata fails at render' 1 "overlays/kata renders E2E_EGRESS_POSTURE ['open'], want absent"

	root="$(fixture)"
	mutate "${root}/deploy/templates/kata-dind/template.yaml" 's = s.replace("            - name: DOCKER_HOST\n", "            - {value: open, name: E2E_EGRESS_POSTURE}\n            - name: DOCKER_HOST\n", 1)'
	run_checker "${root}"
	expect 'an opt-out set in the Kata template fails at render' 1 "overlays/kata renders E2E_EGRESS_POSTURE"
else
	echo "skip render cases: kubectl not on PATH"
fi

# --require-render is what CI passes, so a runner that lost kubectl refuses
# rather than passing with half the gate unrun. The checker is run by python3's
# absolute path with an empty PATH, which hides kubectl and nothing it needs.
root="$(fixture)"
rc=0
out="$( (cd "${root}" && PATH="${WORKDIR}/empty" "$(command -v python3)" "${CHECKER}" --require-render) 2>&1 )" || rc=$?
expect '--require-render without kubectl refuses' 2 'kubectl is not on PATH'
rc=0
out="$( (cd "${root}" && PATH="${WORKDIR}/empty" "$(command -v python3)" "${CHECKER}") 2>&1 )" || rc=$?
expect 'without kubectl the render half skips and says so' 0 'render checks were skipped'

# --- refusals ----------------------------------------------------------------
#
# An empty extraction is a parser that stopped matching, and every check above
# would then pass over nothing. Those cases must refuse (rc 2), never report a
# consistent tree.

root="$(fixture)"
: > "${root}/${DEPLOYMENTS}"
run_checker "${root}"
expect 'an empty deployment file refuses' 2 'no mirror Deployments found'

root="$(fixture)"
python3 - "${root}/${WIRING}" <<'PY'
import re, sys
p = sys.argv[1]
s = open(p).read()
s = re.sub(r"\n  registry-mirrors: >-\n(    .*\n)+", "\n", s)
open(p, "w").write(s)
PY
run_checker "${root}"
expect 'a missing map key refuses' 2 'no block scalar named registry-mirrors'

root="$(fixture)"
python3 - "${root}/${WIRING}" <<'PY'
import sys
p = sys.argv[1]
s = open(p).read()
s = s.replace('"registry-mirrors": [', '"registry-mirrors" [')
open(p, "w").write(s)
PY
run_checker "${root}"
expect 'invalid daemon.json refuses' 2 'not valid JSON'

root="$(fixture)"
rm "${root}/${SERVICES}"
run_checker "${root}"
expect 'an unreadable file refuses' 2 'cannot read'

root="$(fixture)"
rm "${root}/${DIND}"
run_checker "${root}"
expect 'an unreadable overlay refuses' 2 "cannot read ${DIND}"

if ((fails)); then
	echo "${fails} assertion(s) failed" >&2
	exit 1
fi
echo
echo "all check-registry-mirror-wiring assertions passed"
