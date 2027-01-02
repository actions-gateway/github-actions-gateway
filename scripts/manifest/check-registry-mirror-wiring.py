#!/usr/bin/env python3
"""check-registry-mirror-wiring.py — the mirror set and the job's wiring to it
must name the same endpoints.

Three files hold one fact between them, and none of them can see the others:

  deploy/registry-mirror/base/deployment.yaml   the instances, each with the one
                                                upstream its proxy mode fetches
  deploy/registry-mirror/base/service.yaml      the ClusterIPs clients address
  deploy/dogfood-e2e/base/mirror-wiring.yaml    the tenant ConfigMap, holding
                                                dockerd's daemon.json, the
                                                <upstream>=<mirror> map the ref
                                                rewriting reads, and buildkitd's
                                                buildkitd.toml

Each mirror's upstream is read from REGISTRY_PROXY_REMOTEURL, with Docker Hub's
spelt out below. Each DinD-shaped e2e overlay must carry both the daemon.json mount and
the REGISTRY_MIRRORS env, and E2E_EGRESS_POSTURE=open on the DinD overlay only.
The rootless-buildkit overlay has no dockerd and must mount buildkitd.toml;
those checks run against the overlay source and again against the render, which
without kubectl prints a skip that --require-render turns into a refusal. Why
each: docs/development/testing.md § The registry-mirror gates.

Usage: check-registry-mirror-wiring.py [--require-render]

Exit: 0 the three agree, 1 they do not, 2 a read that could not be taken — an
empty extraction is a parser that stopped matching, and grading a wiring green
off one is the failure this gate would otherwise become.
"""

import json
import re
import shutil
import subprocess
import sys
from pathlib import Path

MIRROR_DEPLOYMENTS = Path("deploy/registry-mirror/base/deployment.yaml")
MIRROR_SERVICES = Path("deploy/registry-mirror/base/service.yaml")
WIRING = Path("deploy/dogfood-e2e/base/mirror-wiring.yaml")
BASE_KUSTOMIZATION = Path("deploy/dogfood-e2e/base/kustomization.yaml")

# Overlay kustomization -> the E2E_EGRESS_POSTURE it must set (None: must not),
# and where its dockerd reads daemon.json.
OVERLAYS = {
    Path("deploy/dogfood-e2e/overlays/kata/kustomization.yaml"): (None, "/etc/docker/daemon.json"),
    Path("deploy/dogfood-e2e/overlays/dind/kustomization.yaml"): ("open", "/etc/docker/daemon.json"),
    Path("deploy/dogfood-e2e/overlays/rootless-dind/kustomization.yaml"): (
        None, "/home/rootless/.config/docker/daemon.json"),
}

# The overlay whose only registry client is buildkitd.
BUILDKIT_OVERLAY = Path("deploy/dogfood-e2e/overlays/rootless-buildkit/kustomization.yaml")
BUILDKIT_CONFIG = "/home/user/.config/buildkit/buildkitd.toml"

PORT = "5000"
CLUSTER_DOMAIN = "svc.cluster.local"

# The one instance whose proxy.remoteurl host is not its upstream: Docker Hub's
# v2 API is served from registry-1.docker.io, while every ref names docker.io.
REMOTE_HOST_ALIASES = {"registry-1.docker.io": "docker.io"}

NAME_RE = re.compile(r"^  name: (\S+)$", re.M)
NAMESPACE_RE = re.compile(r"^  namespace: (\S+)$", re.M)
KIND_RE = re.compile(r"^kind: (\S+)$", re.M)
REMOTEURL_RE = re.compile(r"^\s+- name: REGISTRY_PROXY_REMOTEURL\n\s+value: (\S+)$", re.M)

WIRING_RESOURCE_RE = re.compile(r"^  - mirror-wiring\.yaml$", re.M)
VOLUME_RE = re.compile(
    r"configMap:\n\s+name: registry-mirror-wiring\n\s+items:\n\s+- key: daemon\.json\n")
ENV_RE = re.compile(
    r"name: REGISTRY_MIRRORS\n\s+valueFrom:\n\s+configMapKeyRef:\n"
    r"\s+name: registry-mirror-wiring\n\s+key: registry-mirrors\n")
POSTURE_RE = re.compile(r"name: E2E_EGRESS_POSTURE\n\s+value: (\S+)\n")

BUILDKIT_VOLUME_RE = re.compile(
    r"configMap:\n\s+name: registry-mirror-wiring\n\s+items:\n\s+- key: buildkitd\.toml\n")
BUILDKIT_MOUNT_RE = re.compile(rf"^\s+mountPath: {re.escape(BUILDKIT_CONFIG)}$", re.M)
TOML_TABLE_RE = re.compile(r'^\[registry\."([^"]+)"\]\n\s+(.+)$', re.M)

# The same facts as kustomize prints them: block style, keys sorted.
RENDERED_ENV_RE = re.compile(
    r"- name: REGISTRY_MIRRORS\n\s+valueFrom:\n\s+configMapKeyRef:\n"
    r"\s+key: registry-mirrors\n\s+name: registry-mirror-wiring\n")
RENDERED_BUILDKIT_MOUNT_RE = re.compile(rf"^\s+- mountPath: {re.escape(BUILDKIT_CONFIG)}$", re.M)
RENDERED_POSTURE_RE = re.compile(r"- name: E2E_EGRESS_POSTURE\n\s+value: (\S+)\n")


class Refusal(Exception):
    """A read that could not be taken. Never a verdict on the wiring."""


def documents(path):
    """Yield the YAML documents of path as raw text, comments and all."""
    try:
        text = path.read_text()
    except OSError as exc:
        raise Refusal(f"cannot read {path}: {exc}") from exc
    return [d for d in re.split(r"^---$", text, flags=re.M) if d.strip()]


def one(matches, what, path):
    if len(matches) != 1:
        raise Refusal(f"{path}: expected exactly one {what} per document, found {len(matches)}")
    return matches[0]


def read_instances():
    """Map instance name -> (namespace, upstream host), from the Deployments."""
    instances = {}
    for doc in documents(MIRROR_DEPLOYMENTS):
        kinds = KIND_RE.findall(doc)
        if "Deployment" not in kinds:
            continue
        name = one(NAME_RE.findall(doc), "metadata.name", MIRROR_DEPLOYMENTS)
        namespace = one(NAMESPACE_RE.findall(doc), "metadata.namespace", MIRROR_DEPLOYMENTS)
        url = one(REMOTEURL_RE.findall(doc), "REGISTRY_PROXY_REMOTEURL", MIRROR_DEPLOYMENTS)
        host = url.split("://", 1)[-1].rstrip("/")
        instances[name] = (namespace, REMOTE_HOST_ALIASES.get(host, host))
    if not instances:
        raise Refusal(f"{MIRROR_DEPLOYMENTS}: no mirror Deployments found")
    return instances


def read_services():
    names = set()
    for doc in documents(MIRROR_SERVICES):
        if "Service" not in KIND_RE.findall(doc):
            continue
        names.add(one(NAME_RE.findall(doc), "metadata.name", MIRROR_SERVICES))
    if not names:
        raise Refusal(f"{MIRROR_SERVICES}: no mirror Services found")
    return names


def read_block(text, key):
    """Return the body of a `  <key>: |`/`>-` block scalar, lines joined as the
    scalar's own style joins them: literal keeps newlines, folded uses spaces."""
    match = re.search(rf"^  {re.escape(key)}: ([|>][+-]?)\n", text, re.M)
    if not match:
        raise Refusal(f"{WIRING}: no block scalar named {key}")
    style = match.group(1)[0]
    lines = []
    for line in text[match.end():].splitlines():
        if line.strip() and not line.startswith("    "):
            break
        lines.append(line[4:])
    joiner = "\n" if style == "|" else " "
    body = joiner.join(line for line in lines if line.strip())
    if not body:
        raise Refusal(f"{WIRING}: block scalar {key} is empty")
    return body


def read_wiring():
    try:
        text = WIRING.read_text()
    except OSError as exc:
        raise Refusal(f"cannot read {WIRING}: {exc}") from exc

    pairs = {}
    for entry in read_block(text, "registry-mirrors").split():
        if "=" not in entry:
            raise Refusal(f"{WIRING}: registry-mirrors entry '{entry}' is not <upstream>=<endpoint>")
        upstream, endpoint = entry.split("=", 1)
        pairs[upstream] = endpoint

    try:
        daemon = json.loads(read_block(text, "daemon.json"))
    except json.JSONDecodeError as exc:
        raise Refusal(f"{WIRING}: daemon.json is not valid JSON: {exc}") from exc
    return pairs, daemon, dict(TOML_TABLE_RE.findall(read_block(text, "buildkitd.toml")))


def read_text(path):
    try:
        return path.read_text()
    except OSError as exc:
        raise Refusal(f"cannot read {path}: {exc}") from exc


def overlay_problems():
    """What each overlay is missing to put its worker on the wiring."""
    problems = []
    if not WIRING_RESOURCE_RE.search(read_text(BASE_KUSTOMIZATION)):
        problems.append(f"{BASE_KUSTOMIZATION}: does not list mirror-wiring.yaml, so no overlay has the ConfigMap")
    for path, (posture, config) in OVERLAYS.items():
        text = read_text(path)
        if not VOLUME_RE.search(text):
            problems.append(f"{path}: no volume projecting daemon.json from registry-mirror-wiring")
        if not re.search(rf"^\s+mountPath: {re.escape(config)}$", text, re.M):
            problems.append(f"{path}: nothing mounts {config}, so dockerd pulls Hub direct")
        if not ENV_RE.search(text):
            problems.append(
                f"{path}: no REGISTRY_MIRRORS env from registry-mirror-wiring, so the ref rewrite, "
                "helm and buildkit pull direct")
        have = POSTURE_RE.findall(text)
        want = [posture] if posture else []
        if have != want:
            problems.append(
                f"{path}: E2E_EGRESS_POSTURE must be {want or 'absent'}, have {have or 'absent'} "
                "(scripts/e2e/egress-negatives.sh skips on 'open' alone)")
    text = read_text(BUILDKIT_OVERLAY)
    if not (BUILDKIT_VOLUME_RE.search(text) and BUILDKIT_MOUNT_RE.search(text)):
        problems.append(
            f"{BUILDKIT_OVERLAY}: buildkitd.toml from registry-mirror-wiring is not mounted at "
            f"{BUILDKIT_CONFIG}, so buildkitd pulls direct")
    return problems


def rendered_problems(require):
    """overlay_problems' per-overlay checks, against what kustomize renders."""
    if not shutil.which("kubectl"):
        if require:
            raise Refusal("--require-render was passed and kubectl is not on PATH, so the render checks did not run")
        print("note: kubectl not on PATH (it is e2e-tier in scripts/ci/check-tools.sh), "
              "so the render checks were skipped")
        return []
    problems = []
    for path, (posture, config) in OVERLAYS.items():
        overlay = path.parent
        result = subprocess.run(["kubectl", "kustomize", str(overlay)],
                                capture_output=True, text=True, check=False)
        if result.returncode != 0:
            problems.append(f"`kubectl kustomize {overlay}` does not render: {result.stderr.strip()}")
            continue
        text = result.stdout
        if not re.search(rf"^\s+- mountPath: {re.escape(config)}$", text, re.M):
            problems.append(f"{overlay} renders no {config} mount")
        if not RENDERED_ENV_RE.search(text):
            problems.append(f"{overlay} renders no REGISTRY_MIRRORS env from registry-mirror-wiring")
        have = RENDERED_POSTURE_RE.findall(text)
        want = [posture] if posture else []
        if have != want or (not posture and "E2E_EGRESS_POSTURE" in text):
            problems.append(
                f"{overlay} renders E2E_EGRESS_POSTURE {have or 'absent'}, want {want or 'absent'} "
                "(scripts/e2e/egress-negatives.sh skips on 'open' alone)")
    overlay = BUILDKIT_OVERLAY.parent
    result = subprocess.run(["kubectl", "kustomize", str(overlay)],
                            capture_output=True, text=True, check=False)
    if result.returncode != 0:
        problems.append(f"`kubectl kustomize {overlay}` does not render: {result.stderr.strip()}")
    elif not RENDERED_BUILDKIT_MOUNT_RE.search(result.stdout):
        problems.append(f"{overlay} renders no {BUILDKIT_CONFIG} mount")
    return problems


def main(argv):
    require_render = False
    for arg in argv:
        if arg == "--require-render":
            require_render = True
        else:
            print(f"REFUSED: unknown argument {arg}", file=sys.stderr)
            return 2
    try:
        instances = read_instances()
        services = read_services()
        pairs, daemon, buildkit = read_wiring()
        problems = overlay_problems() + rendered_problems(require_render)
    except Refusal as exc:
        print(f"REFUSED: {exc}", file=sys.stderr)
        return 2

    for name in sorted(set(instances) - services):
        problems.append(f"{name}: a Deployment with no Service of the same name")
    for name in sorted(services - set(instances)):
        problems.append(f"{name}: a Service with no Deployment of the same name")

    expected = {}
    for name, (namespace, upstream) in sorted(instances.items()):
        want_name = "mirror-" + upstream.replace(".", "-")
        if name != want_name:
            problems.append(
                f"{name}: proxies {upstream}, so it must be named {want_name} "
                "(the ConfigMap and the validation batteries derive one from the other)"
            )
        expected[upstream] = f"{name}.{namespace}.{CLUSTER_DOMAIN}:{PORT}"

    for upstream in sorted(set(expected) - set(pairs)):
        problems.append(
            f"{upstream}: served by a mirror instance but absent from the ConfigMap's "
            "registry-mirrors map, so the job pulls it direct"
        )
    for upstream in sorted(set(pairs) - set(expected)):
        problems.append(
            f"{upstream}: named in the ConfigMap's registry-mirrors map with no mirror "
            "instance behind it, so every pull of it fails"
        )
    for upstream in sorted(set(expected) & set(pairs)):
        if pairs[upstream] != expected[upstream]:
            problems.append(
                f"{upstream}: the map points at {pairs[upstream]}, "
                f"but its instance is at {expected[upstream]}"
            )

    endpoints = sorted(expected.values())
    insecure = sorted(daemon.get("insecure-registries", []))
    if insecure != endpoints:
        problems.append(
            "daemon.json insecure-registries must list every mirror endpoint "
            "(transport is plain HTTP, which dockerd refuses otherwise): "
            f"have {insecure}, want {endpoints}"
        )

    hub = expected.get("docker.io")
    want_mirrors = [f"http://{hub}"] if hub else []
    if daemon.get("registry-mirrors", []) != want_mirrors:
        problems.append(
            "daemon.json registry-mirrors must name the docker.io instance and only it "
            "(dockerd mirrors Hub alone; the other upstreams ride the ref rewrite): "
            f"have {daemon.get('registry-mirrors', [])}, want {want_mirrors}"
        )

    want_tables = {upstream: f'mirrors = ["{endpoint}"]' for upstream, endpoint in expected.items()}
    want_tables.update(dict.fromkeys(endpoints, "http = true"))
    for table in sorted(set(want_tables) | set(buildkit)):
        if buildkit.get(table) != want_tables.get(table):
            problems.append(
                f'buildkitd.toml [registry."{table}"] is {buildkit.get(table) or "absent"}, '
                f'want {want_tables.get(table) or "absent"}')

    if problems:
        print("registry-mirror wiring is inconsistent:", file=sys.stderr)
        for problem in problems:
            print(f"  - {problem}", file=sys.stderr)
        print(
            "\nThe files that must agree:\n"
            f"  {MIRROR_DEPLOYMENTS}\n  {MIRROR_SERVICES}\n  {WIRING}\n"
            f"  {BASE_KUSTOMIZATION}\n"
            + "".join(f"  {path}\n" for path in [*OVERLAYS, BUILDKIT_OVERLAY]),
            file=sys.stderr,
        )
        return 1

    print(f"registry-mirror wiring is consistent over {len(expected)} upstreams and "
          f"{len(OVERLAYS) + 1} overlays: " + ", ".join(sorted(expected)))
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
