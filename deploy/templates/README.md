# Runner template library

Ready-to-apply `ClusterRunnerTemplate` entries, so a new operator starts from a validated worker pod shape instead of hand-authoring one.
A `RunnerSet` selects an entry by name through `templateRef`; forking to your own template later is the same field pointing somewhere else.

The operator-facing walkthrough (prerequisites, how to adopt an entry, how to fork one) is [docs/operations/runner-template-library.md](../../docs/operations/runner-template-library.md).
This page is the map.

```text
deploy/templates/
  plain/              # no Docker, no elevated capabilities        <- start here
  kata-plain/         # the same, in a micro-VM
  rootless-buildkit/  # image builds with no Docker daemon
  rootless-dind/      # Docker that is not root on the node
  kata-dind/          # Docker in a micro-VM, no privileged container
  privileged-dind/    # Docker with host-kernel exposure           <- fallback only
```

## Which entry

Pick by what the job does, not by what the template is called.
A job that sets `container:` or `services:` needs a Docker daemon even if it builds no image, so `plain`, `kata-plain` and `rootless-buildkit` cannot run it.

"kind e2e" is not a template name: it is the DinD shape, delivered as `kata-dind` or `privileged-dind` depending on what the cluster can do.

| Your jobs | Entry | Why |
|---|---|---|
| Unit tests, lint, deploys, anything that needs no Docker daemon | `plain` | No daemon, no capabilities. Composes with the AGC's security gap-fill instead of opting out of it. |
| The same jobs, from code you do not trust | `kata-plain` | `plain` with a guest kernel around every job, so an escape reaches a throwaway VM. Needs nested virtualisation and a Kata runtime on the nodes. |
| Build container images from code you trust, and nothing else needs Docker | `rootless-buildkit` | No daemon, no privileged container, and a namespace at Pod Security `baseline`. Needs [two profiles on the nodes](../node-profiles/rootless-buildkit/README.md). |
| Run a nested cluster (kind), build images with a Docker daemon, or build images from code you do not trust | `kata-dind` | A real Docker daemon whose blast radius is a throwaway guest kernel. Needs nested virtualisation and a Kata runtime on the nodes. (`docker compose` needs a `workerImage` that ships the plugin — see below.) |
| Use `container:`, `services:` or `docker run`, or build with a Docker daemon, where Kata is not available | `rootless-dind` | A Docker daemon that is not root on the node, in a namespace at Pod Security `baseline`. Needs Kubernetes 1.35 and [a node installer](../node-profiles/rootless-dind/README.md). It cannot run kind. |
| What neither of those can run, such as kind without Kata | `privileged-dind` | A Docker daemon with no isolation. Assume a job escapes to the node, whoever wrote it, and [make the node hold little](../../docs/operations/runner-template-library.md#running-privileged-dind-assume-the-node-is-lost). |

For jobs that need Docker, reach for `rootless-buildkit` first where it is enough and you trust the code, then `kata-dind`, then `rootless-dind`: a privileged dockerd exposes the host kernel to every job that lands on it, so an escape reaches the node.

`privileged-dind` is not merely a fallback for the unlucky, though.
Kata needs nested virtualisation or bare metal, which rules out GPU builds (a GPU cannot be passed through into a nested guest), every AMD- and Arm-powered GCE machine family, and every AWS instance outside the Intel families EC2 enables it on.
The operator doc [sets out where Kata is and is not an option](../../docs/operations/runner-template-library.md#choosing-an-entry).

## Before you apply

Each entry is opt-in and applied on its own:

```bash
kubectl apply -k deploy/templates/plain
```

There is no aggregate kustomization that applies them all, and no entry carries the `actions-gateway.com/is-default-template` annotation.
Choosing a cluster default stays an operator decision; the resolution ladder is `templateRef`, then the gateway default, then the cluster-default annotation.

Every entry runs a job as applied.
What all but `plain` still need is cluster groundwork, not edits:

- **No DinD entry sets `spec.workerImage`**, so the AGC gap-fills its digest-pinned default.
  That image installs the docker static bundle into `/usr/bin` and ships a buildx plugin, so the runner container already has the client the dockerd sidecar is the daemon for.
  Set the field only when your jobs need more: `docker compose` or a CLI and buildx GAG pins itself (`ghcr.io/actions-gateway/build-runner`, pinned by digest from the release notes), or a toolchain of your own — [`scripts/dogfood/e2e-runner/Dockerfile`](../../scripts/dogfood/e2e-runner/Dockerfile) is a worked example.
- **`rootless-buildkit` needs a seccomp and an AppArmor profile on its nodes**, which [`deploy/node-profiles/rootless-buildkit`](../node-profiles/rootless-buildkit/README.md) installs once a cluster admin applies it.
  Its builder also needs [a route to your registries](../../docs/operations/runner-template-library.md#rootless-buildkit), which GAG's default egress policy does not give it.
- **`rootless-dind` needs the same two kinds of profile and a device plugin**, which [`deploy/node-profiles/rootless-dind`](../node-profiles/rootless-dind/README.md) installs, and [at least one warm node](../../docs/operations/runner-template-library.md#rootless-dind) on most autoscaled pools.
- **`kata-plain`, `kata-dind` and `privileged-dind` need cluster prerequisites GAG deliberately never installs**: node pools, Kata runtime handlers, `RuntimeClass` objects, PSA labels.
  Each template's header comment lists its own; the operator doc collects them.

## Patching an entry

Use **JSON 6902**, not a strategic merge, for anything that reaches into a list.

kustomize has no OpenAPI schema for a CRD, so a strategic-merge patch against one degrades to an RFC 7386 JSON merge patch, and that **replaces a list wholesale instead of merging it by key**.
A patch that names only `initContainers[0].resources` silently drops that container's `image`, `restartPolicy`, capability set and startup probe, then renders at exit 0.
Measured on kustomize v5.8.1 (kubectl 1.36).

Scalars and maps are safe either way.
Lists are not.

```yaml
patches:
  - target:
      group: actions-gateway.com
      version: v2
      kind: ClusterRunnerTemplate
      name: kata-dind
    patch: |
      - op: replace
        path: /spec/workerImage
        value: ghcr.io/myorg/build-runner:1.2.3
      - op: add
        path: /spec/podTemplate/spec/volumes/0/ephemeral/volumeClaimTemplate/spec/storageClassName
        value: my-block-sc
```

[`deploy/dogfood-e2e/overlays/`](../dogfood-e2e/README.md) is the worked example: GAG's own end-to-end suite runs on these bases, patching in its cluster specifics and nothing else.

## What may ship here

**Only what CI exercises.** A shipped golden template is an implicit claim that it works, so membership is gated on evidence, in two layers:

1. Every entry is applied to a real apiserver on every integration run (`TestTemplateLibrary_Admitted` in [`cmd/agc/internal/controller/integration`](../../cmd/agc/internal/controller/integration)), which proves it satisfies the CRD schema and the v2 reserved-field CEL rules.
2. Every entry but `plain` is additionally a base GAG's own dogfood cluster runs real jobs on for every release candidate (`kata-plain`, `rootless-buildkit` and `rootless-dind` from `v2.3.0`), which is what makes its pod shape a validated claim rather than a plausible one.

[`scripts/ci/check-template-library.sh`](../../scripts/ci/check-template-library.sh) reconciles the two sets on every `make check`: an entry added here without a dogfood overlay consuming it fails the gate unless it is declared inert in that script, with the reason.
An overlay that stops consuming the library fails it too.

Excluded for exactly this reason, and revisited when the evidence changes: gVisor and sysbox have no template-level coverage in this repo, so shipping them would claim a validation that does not exist ([appendix-b-worker-isolation.md](../../docs/design/appendix-b-worker-isolation.md)).

The release candidate jobs run in GAG's own setup, so a new entry also needs [three checks done by hand](../../docs/development/testing.md#before-you-add-a-template).
