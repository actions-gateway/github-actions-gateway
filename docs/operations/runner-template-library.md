# Runner template library

GAG ships four ready-to-apply worker pod shapes under [`deploy/templates/`](https://github.com/actions-gateway/github-actions-gateway/tree/main/deploy/templates), so you can start from a validated template instead of hand-authoring one.
A `RunnerSet` picks one by name, and moving to your own template later is the same field pointing somewhere else.

Apply one, point a `RunnerSet` at it, done:

```bash
kubectl apply -k deploy/templates/plain
```

```yaml
apiVersion: actions-gateway.com/v2
kind: RunnerSet
metadata:
  name: linux
  namespace: team-a
spec:
  gatewayRef: { name: team-a-gateway }
  templateRef:
    name: plain
    kind: ClusterRunnerTemplate
  runnerLabels: ["linux"]
```

## Choosing an entry

Pick by what your jobs do, and first by whether they need a Docker daemon.
A job that sets `container:` or `services:`, or runs `docker compose`, needs one even if it builds no image, so `plain`, `kata-plain` and `rootless-buildkit` cannot run it.
[Which shape fits](../worker-isolation.md#which-shape-fits) has the same choice as a flowchart.

Workload names are rows in this table, not template names: "kind end-to-end tests" is the Docker-in-Docker shape, delivered as `kata-dind` or `privileged-dind` depending on what your nodes can do.

| Your jobs | Entry | What you get |
|---|---|---|
| Unit tests, lint, deploys, anything that needs no Docker daemon | `plain` | No Docker daemon, no elevated capabilities, and GAG's security gap-fill applies to it rather than being opted out of. |
| The same jobs, where you want a kernel boundary around each one | `kata-plain` | `plain` inside a KVM micro-VM. An escape reaches a throwaway guest kernel, and the namespace can stay at `baseline` or `restricted`. |
| Build container images from code you trust, and nothing else needs Docker | `rootless-buildkit` | No Docker daemon, no privileged container, and a namespace at Pod Security `baseline`. Needs [two profiles installed on the nodes](#rootless-buildkit). |
| Run a nested cluster, build images with a Docker daemon, or build images from strangers' pull requests | `kata-dind` | A real Docker daemon inside a KVM micro-VM. An escape reaches a throwaway guest kernel, not your node. |
| Use `container:`, `services:` or `docker run`, or build with a Docker daemon, where Kata is not an option (see below) | `rootless-dind` | A Docker daemon that is not root on your node, with no privileged container, in a namespace at `baseline`. Needs [Kubernetes 1.35 and some node setup](#rootless-dind), and cannot run `kind`. |
| What neither of those can run, such as `kind` without Kata | `privileged-dind` | A Docker daemon with no isolation. Plan for a job escaping to the node, [whoever wrote it](#running-privileged-dind-assume-the-node-is-lost). |

For jobs that need Docker, prefer `rootless-buildkit` when building images is all they need it for, `kata-dind` next, and `rootless-dind` over `privileged-dind` where you cannot have Kata.
**For pull requests from strangers, prefer `kata-dind` even for image builds.** A job in `rootless-buildkit` or `rootless-dind` shares the node's kernel, so one that exploits a kernel bug reaches the node.
Where Kata is not an option, both are still much stronger boundaries than `privileged-dind`.
Where your nodes run Kata, `kata-plain` is the entry to mark as [your cluster default](#nothing-ships-as-a-cluster-default), with `kata-dind` named only by the sets whose jobs need Docker.
A privileged dockerd exposes the host kernel to every job that lands on that template, so a container escape from any one job reaches the node.

**But "when you can have it" excludes more than it sounds like.** Kata needs a KVM-capable host, which on a cloud provider means nested virtualisation or bare metal, and that is not universally available:

- **GPU builds are the clearest case.** Getting a GPU into a Kata guest needs VFIO/IOMMU passthrough, which a cloud instance does not expose to a nested guest; NVIDIA's GPU Operator supports Kata in single-GPU-passthrough mode only, and does not support configuring only some GPUs on a node for it.
  If your jobs build on GPU instances, `privileged-dind` is the realistic path, not a concession.
- **CPU architecture and machine family.** Google Compute Engine excludes E2, memory-optimized, H4D, and every AMD- and Arm-powered VM from nested virtualisation.
  On AWS it is a per-instance opt-in confined to selected Intel families, so an AMD, Graviton, or GPU instance still means `.metal` or nothing (the [current list](kata-dind-workloads.md#prerequisite--nested-virtualization-nodes), fetched 2026-08-12).
- Where nested virtualisation does work, expect a measured performance cost: GCE documents 10% or more for CPU-bound work, potentially more for I/O-bound.

So treat this as a real choice rather than a fallback with a bad reputation.
If Kata is unavailable to you, start from `rootless-buildkit` for image builds and [`rootless-dind`](#rootless-dind) for jobs that need a Docker daemon, and keep `privileged-dind` for the jobs that fail on both.
Where you land on `privileged-dind`, read the next section before you apply it.

## Running `privileged-dind`: assume the node is lost

Every `privileged-dind` deployment should assume that a job escapes to the node.
Trusting the repository's authors does not prevent it.
A trusted repository still runs third-party actions and dependencies, and a workflow pushed with a stolen token runs as its author, so a compromised job has root on the host kernel whoever wrote the workflow.
Refusing fork pull requests and narrowing egress make that less likely, and both are worth having.
Neither changes what the escape reaches.

An escape from the privileged dockerd reaches everything the node holds:

- **Every pod on the node**, with the Secrets and tokens mounted into it, including the runner credential of every other job running there.
- **The kubelet's credential.** Under the [Node authorizer](https://kubernetes.io/docs/reference/access-authn-authz/node/) it can read the Secrets and ConfigMaps of every pod bound to that node, so whatever lands there widens what an escape can read.
- **The node's cloud identity.** The worker NetworkPolicy keeps the metadata server off the pod network only, and an escaped process is on the host network.
  On GKE, Workload Identity does not intercept host-network traffic, which goes to the Compute Engine metadata server and gets the node's service account ([GKE: About Workload Identity Federation](https://cloud.google.com/kubernetes-engine/docs/concepts/workload-identity), read 2026-11-11).
- **The container runtime**, and through it every container on the node.

A dedicated node pool keeps other tenants' workers off that node.
It does not shrink what the node itself holds.
So make the node hold as little as possible:

1. **Give the pool a node identity with minimal permissions.** On GKE, that is a custom node service account holding `roles/container.defaultNodeServiceAccount` rather than the Compute Engine default account ([GKE: Configure node service accounts](https://cloud.google.com/kubernetes-engine/security/configure-node-service-accounts), read 2026-11-11).
   On AWS, a restrictive instance profile.
   This is the one control that bounds what the escape gets from the cloud.
2. **Turn Workload Identity on.** It does not stop an escape reading the node's identity.
   It does close the pod-network path to the node's credentials before any escape, and it lets a job that needs a cloud credential get its own, so nothing pushes you to widen the node identity in step 1.
   [Running DinD workloads under Kata](kata-dind-workloads.md#kata-does-not-close-the-metadata-server-path) has the GKE commands, and the AWS and Azure equivalents.
3. **Taint the pool, and pin this template's workers to it.** The two halves do different jobs.
   The taint keeps everything else off: the GMC, AGC and egress-proxy pods carry no toleration unless one is set (the chart's `tolerations` value, or `spec.scheduling`), so they stay off by default, along with the Secrets their pods mount.
   A toleration only permits, though, so the workers also need a `nodeSelector` or required node affinity for the pool, or they can schedule beside the controllers on an untainted node.
   The template ships with neither, so add both with a JSON 6902 patch ([why not a strategic merge](#a-strategic-merge-patch-against-a-custom-resource-deletes-list-entries)).
   A tenant can set `spec.scheduling` on its own `ActionsGateway` and `EgressProxy`, and a toleration naming the pool's taint lets those pods onto it.
   The [placement policy samples](admission-policies.md#governing-where-gag-pods-schedule) stop that at admission: they pin the AGC and proxy to other pools and, once their reporting-only rule is enforced, deny them the worker pool's toleration.
   A DaemonSet that tolerates every taint still lands on the pool, so check what its service account can do.
4. **Use one pool per tenant.** Another tenant's worker on the same node is one more pod the escape reaches.

## Prerequisites you supply

GAG never installs runtime handlers, `RuntimeClass` objects, or node pools.
That is deliberate and unchanged by the library ([Running DinD workloads under Kata](kata-dind-workloads.md) covers the split in full).
Each entry needs a different amount of groundwork.

### Every entry

The v2 CRDs must be installed (the opt-in `actions-gateway-crds-v2` chart), and the namespace must be a marked tenant namespace per [Tenant onboarding](tenant-onboarding.md).

### `rootless-buildkit`

This entry runs BuildKit's rootless daemon, `buildkitd`, as a sidecar.
It needs no privileged container and no added capability, and its namespace stays at `baseline`, which is GAG's default profile.

**Install two profiles on the nodes first.** As a cluster admin, scope the DaemonSet to your worker pool ([how](../../deploy/node-profiles/rootless-buildkit/README.md)), then:

```bash
kubectl apply -k deploy/node-profiles/rootless-buildkit
```

Rootless BuildKit creates a user namespace and mounts inside it, and a container's default profiles block both.
On both of GKE's node images, Container-Optimized OS and Ubuntu, a build failed with both at `RuntimeDefault`, failed again with only the seccomp profile replaced, and succeeded with both replaced (measured 2027-01-01, GKE 1.36, containerd 2.2.7).
Pod Security `baseline` refuses `Unconfined` for both and allows `Localhost`, which is why the template names profiles instead of switching them off.
[What they loosen](../../deploy/node-profiles/rootless-buildkit/README.md#what-the-profiles-loosen) is worth reading before you apply them.

**Give the sidecar a route to your registries.** By default a worker reaches cluster DNS and GAG's egress proxy, which carries GitHub traffic only ([the default posture](security-operations.md#tenant-egress-posture--deliberate-widening)).
`buildkitd` does the pulling and pushing, and the proxy settings GAG gives the runner container do not reach it.
So on a cluster whose network plugin enforces NetworkPolicy, a build that pulls from Docker Hub times out until you add a route:

- **In-cluster registry mirrors**, for base images from public registries.
  Deploy [`deploy/registry-mirror`](../../deploy/registry-mirror/README.md) and mount a `buildkitd.toml` that names the mirrors, as [the dogfood overlay](../../deploy/dogfood-e2e/overlays/rootless-buildkit/kustomization.yaml) does.
- **An extra NetworkPolicy**, for a registry with fixed addresses ([example](security-operations.md#tenant-egress-posture--deliberate-widening)).

The mirrors only serve pulls, so a registry outside the worker's default reach needs the NetworkPolicy before you can push to it.
A `RUN` step that downloads packages needs a route too.

**Point the job's `buildx` at the sidecar.** The runner image already has the client:

```yaml
steps:
  - uses: actions/checkout@v7
  - run: |
      docker buildx create --use --driver remote unix:///run/buildkit/buildkitd.sock
      docker buildx build --push --tag ghcr.io/my-org/my-image:latest .
```

There is no Docker daemon, so `docker run`, `docker compose`, `load: true`, and a job's `container:` or `services:` do not work here.

**If a worker does not start,** the pod says why:

| The pod shows | Cause | Fix |
|---|---|---|
| `Init:CreateContainerError`, with `apparmor profile not found gag-rootless-buildkit`, or `cannot load seccomp profile` where the node runs no AppArmor | The node has no profile yet | Install it. The pod recovers by itself if the profile arrives before GAG deletes it for staying `Pending`, after 10 minutes by default (`spec.pendingPodDeadline`). |
| Status `AppArmor`, `AppArmor is not enabled on the host` | The node runs no AppArmor, as on distributions that use SELinux | Remove the field with the patch below. The pod does not recover. |

```yaml
patches:
  - target:
      group: actions-gateway.com
      version: v2
      kind: ClusterRunnerTemplate
      name: rootless-buildkit
    patch: |
      - op: remove
        path: /spec/podTemplate/spec/initContainers/0/securityContext/appArmorProfile
```

That patch was tested on kind, whose nodes have no AppArmor.
It has not been tested on an SELinux node.
The `apparmor profile not found` text is read from containerd 2.2.7's source, not reproduced.

**Three limits:**

- **It is not for `restricted` namespaces.** `buildkitd` sets up its user namespace through a setuid helper, and `restricted` forbids the privilege escalation that needs.
- **Build steps share the sidecar's process namespace**, so a `RUN` step can signal or trace `buildkitd`.
  The pod runs one job, so it reaches no other job's build.
- **The kernel is still shared.** A build that exploits a kernel bug reaches the node.
  For pull requests from strangers, `kata-dind` is the stronger boundary.

**Its sizes are a starting point.** The sidecar asks for 1 CPU and 2Gi with a 4Gi memory limit.
Compiling this repository's Go dependencies inside it filled the limit with page cache and was never killed for memory (one run on kind); [re-measure for your builds](worker-rightsizing.md).

### `rootless-dind`

This entry runs a real Docker daemon as a sidecar, as an unprivileged user inside a pod that has a user namespace of its own.
Root in that pod is an ordinary user on your node.
No container in it is privileged, and its namespace stays at `baseline`, GAG's default profile.

**Check your cluster first:**

| Requirement | Why |
|---|---|
| Kubernetes 1.35 or later | Earlier versions refuse the pod at `baseline`: it mounts `/proc` unmasked, which 1.35 began to allow for a pod with its own user namespace. 1.34 was measured refusing the same setting. |
| A kernel and container runtime with [user namespace support for pods](https://kubernetes.io/docs/concepts/workloads/pods/user-namespaces/) | The pod sets `hostUsers: false`. |
| One warm node in an autoscaled pool, on most clusters | See [below](#a-pool-at-zero-nodes-may-never-start). |

**Then set up the nodes.** As a cluster admin, scope the DaemonSet to your worker pool ([how](../../deploy/node-profiles/rootless-dind/README.md)), then:

```bash
kubectl apply -k deploy/node-profiles/rootless-dind
```

It installs a seccomp and an AppArmor profile, and a device plugin that lets a worker use `/dev/net/tun`, which the daemon's network needs.
On Ubuntu nodes that restrict user namespaces it also loads [a profile that loosens the node itself](../../deploy/node-profiles/rootless-dind/README.md#ubuntu-nodes).
[What they loosen](../../deploy/node-profiles/rootless-dind/README.md#what-this-loosens) is worth reading before you apply them.

**Give the sidecar a route to your registries**, as for [`rootless-buildkit`](#rootless-buildkit): the daemon does the pulling, and GAG's proxy settings do not reach it.
Mount a mirror configuration at `/home/rootless/.config/docker/daemon.json`, as [the dogfood overlay](../../deploy/dogfood-e2e/overlays/rootless-dind/kustomization.yaml) does; a rootless daemon does not read `/etc/docker`.
If your jobs push to a registry they start on `localhost`, add it to `insecure-registries` too, for example `localhost:5000`: with the mirror configured and that entry missing, Docker 29.10.2 insisted on HTTPS for it.

**Jobs need no change.** `container:`, `services:`, container actions, `docker run`, `docker build` and `docker buildx build` work as they do on a GitHub-hosted runner.

#### A pool at zero nodes may never start

A worker asks the scheduler for one `devic.es/tun`, which a node offers only once the device plugin runs on it.
An autoscaler sizing up from zero has no node to look at, so it may conclude that no new node would help, and the worker stays `Pending`.

- **On GKE, keep the pool at one node or more.** The autoscaler's Google Cloud provider learns of such a resource only from the node pool's startup settings, which GKE manages.
  This is read from the autoscaler's source, not reproduced.
- **On a self-managed Cluster Autoscaler**, check whether your provider lets you declare the resource on the node group.

#### Limits

- **`kind` does not run here.** It needs to manage cgroups, which this daemon cannot.
- **Per-container limits are ignored.** `docker run --memory 64m` is accepted and has no effect.
- **The sidecar's memory limit covers the daemon and everything it runs.** Reaching it kills all of them at once, and the job fails.
  The entry allows 4Gi; [size it for your jobs](worker-rightsizing.md).
- **Files a container writes as root belong to user 1000** on the runner, which runs as 1001, so a later step outside the container may be unable to change them.
- **It is not for `restricted` namespaces**, for the same reason as `rootless-buildkit`.
- **The kernel is still shared.** A job that exploits a kernel bug reaches the node.
  For pull requests from strangers, `kata-dind` is the stronger boundary.

**If a worker does not start:**

| The pod shows | Cause | Fix |
|---|---|---|
| `Pending`, with `Insufficient devic.es/tun` | No node in reach runs the device plugin | Check the `rootless-dind-node` pods in `gag-rootless-dind-nodes`, and [the pool's size](#a-pool-at-zero-nodes-may-never-start). |
| Refused, with `procMount` in the message | Kubernetes is older than 1.35 | Upgrade, or use another entry. |
| Status `AppArmor`, `AppArmor is not enabled on the host` | The node runs no AppArmor | Remove `appArmorProfile` from the `dind` container, with [the same kind of patch](#rootless-buildkit) at `/spec/podTemplate/spec/initContainers/2/securityContext/appArmorProfile`. Not tested on an SELinux node. |

### `kata-dind` and `privileged-dind`

**`container:` jobs and container actions work from `v2.3.0`.** Before that they stopped at `/__e/node24/bin/node: no such file or directory`.
The runner hands the daemon paths on its own disk, so both containers now mount the work directory and the runner's Node.js at the same paths.
Two things can undo that:

- **Your own kustomize patch.** One that adds a volume or a mount has to [append to the list](upgrade.md#action-required-if-you-patch-volumes-onto-a-dind-library-template-append-to-the-list), not replace it.
- **A `workerImage` with another runner version.** The `externals` init container copies Node.js from the default runner image, so point its `image` at your own image if your runner is on a different version.

**No runner image of your own, unless your jobs need one.** Neither of these entries sets `spec.workerImage`, so the AGC gap-fills its digest-pinned default.
That image installs the Docker static bundle into `/usr/bin` and ships a buildx plugin, so the runner container already has the *client* that the entry's dockerd sidecar is the *daemon* for.
Both entries run a job as applied.

Set `spec.workerImage` when your jobs need more than that:

| What you need | Point it at |
|---|---|
| `docker compose`, or a CLI and buildx GAG pins and bumps itself rather than whichever versions the runner release vendored | **`ghcr.io/actions-gateway/build-runner`** — the [`worker` image](release.md#the-worker-images-wrapper-worker-build-runner-and-cache-runner) with that tooling replaced. Keyless-signed and SBOM-attested by the same release pipeline as every other first-party image, so `make verify-release` covers it. Pin it by digest from the release notes of the version you are running. |
| `actions/cache` and BuildKit's `type=gha` cache served from the tenant's own namespace | **`ghcr.io/actions-gateway/cache-runner`** — `build-runner` with the runner's `ACTIONS_RESULTS_URL` overwrite disabled, used together with a per-tenant cache server. It is not a library entry, because no CI job runs it as a template; [In-cluster `actions/cache` server](in-cluster-cache.md) has the template to copy. |
| A language toolchain, a cloud CLI, your own root CA | An image you build. `scripts/dogfood/e2e-runner/Dockerfile` in this repo is a worked example, and [In-runner image builds](in-runner-image-builds.md) covers the daemonless alternatives. |

```yaml
spec:
  workerImage: ghcr.io/actions-gateway/build-runner@sha256:<digest from the release notes>
```

**If you do set `spec.workerImage` and it will not pull, the `RunnerSet` reports it within seconds, whatever your capacity gate is set to.** `WorkersNotStarting=True` with `reason: PodsNotStarting`, and the condition message carries the kubelet's own text, which names the image:

```bash
kubectl get runnerset linux -n team-a -o jsonpath='{.status.conditions[?(@.type=="WorkersNotStarting")].message}'
```

The gauge `actions_gateway_runnerset_workers_not_starting` reads `1` for the same window, so this is alertable rather than something you have to go and look for.

`WorkersUnschedulable` will not tell you, and that is correct rather than a gap: a pod that cannot pull its image still scheduled perfectly well, so that condition stays False and `actions_gateway_runnerset_workers_unschedulable` stays 0 for the whole window.
It is reporting the scheduler's verdict, and the scheduler said yes.
The two conditions read opposite halves of `PodScheduled` and can never claim each other's pods, which is why the kubelet's verdict has a condition of its own.

The worker pod says the same thing first-hand, and is where you look for the `Failed` event naming the host it could not resolve:

```bash
kubectl get pods -n team-a -l actions-gateway.com/runner-set=linux
```

**What changes with the capacity gate is the *consequence*, not whether you are told.**

With `spec.capacityGate.mode: Observe`, the set additionally reports `WorkerCapacityDeclined=True` with the same `reason: PodsNotStarting`, and the gateway **stops claiming jobs** for this set rather than repeating the cycle per job ([troubleshooting](troubleshooting.md#the-reason-is-podsnotstarting-the-image-will-not-pull)).
Intake is throttled to one probe job per `pendingPodDeadline` window, not stopped, so the set recovers on its own once the image pulls.
`WorkersNotStarting` is the observation and `WorkerCapacityDeclined` is the intake decision, so a gated set carries both and only the second one says intake is gated.

Without the gate (the default) nothing throttles intake: the pod holds a concurrency slot until the reaper deletes it at `spec.pendingPodDeadline` with a `WorkerPodStuckPending` Warning event, 10 minutes after the pod was created unless you lower that field, and each further job the set acquires starts the same cycle again, spending a single-use runner registration on every one.

**The runner waits for the daemon.** Both entries carry a startup probe on `dockerd`'s port, so the runner container does not start until the daemon is listening.
The probe allows three minutes (36 tries, 5 seconds apart) before the kubelet restarts the sidecar, and until it passes the worker pod stays in `Init`.
A fork that drops the probe loses that wait.

**A namespace at PSA `privileged`, plus GAG's three gates.** Both entries need capabilities that Pod Security Standards `baseline` forbids, and PSA has no Kata-aware level in between.
Tenants cannot self-elevate: the namespace needs all four settings in one object.

```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: team-a
  labels:
    actions-gateway.com/tenant: managed
    actions-gateway.com/security-profile: privileged
    pod-security.kubernetes.io/enforce: privileged
    actions-gateway.com/privileged-profile: allowed      # platform-set eligibility
  annotations:
    actions-gateway.com/allow-profile-downgrade: allowed # platform-set consent
```

Understand what this costs before you set it.
Under the `privileged` profile GAG's `applySecurityDefaults` gap-fill becomes a no-op by design, so the template carries the entire security posture of its workers.
That is the trade the library is meant to improve on: you get a vetted capability set instead of a hand-rolled one, not an exemption from thinking about it.

### `kata-plain` and `kata-dind`

- Nodes with nested virtualisation, and a Kata runtime installed on them (kata-deploy or your distribution's equivalent).
- A `RuntimeClass` named **`kata`**. kata-deploy registers handler-named classes (`kata-qemu`, `kata-clh`, and so on); either register `kata` as an alias or patch `runtimeClassName` to the handler you have.
- For `kata-dind` only, a default `StorageClass` that supports `volumeMode: Block`.
  The template leaves `storageClassName` unset so your cluster default applies; most CSI block drivers qualify, most file and NFS drivers do not.
  Set it explicitly if yours does not.
- A metadata control: Workload Identity, IMDSv2 with hop limit 1, or a `NetworkPolicy` denying `169.254.169.254/32`.
  Kata bounds the kernel, not the pod network.
  GAG measured GKE's service-account token endpoint answering `HTTP 200` from inside a Kata guest, so the metadata server stays reachable even though the container escape path does not.

**The seccomp profile GAG stamps does not filter anything inside the guest.** GAG sets `RuntimeDefault` on a `kata-plain` worker, and that is what admits it under `restricted`, but the job itself runs with no syscall filter.
On Kata 3.32.0 a process in the guest read `Seccomp: 0` (off) from `/proc/self/status`, where the same pod on the default runtime read `2` (filtering), measured 2027-01-01.
That is Kata's default: its `disable_guest_seccomp` setting ships as `true`.
GAG has not measured a guest with the setting turned off.
The other stamps do hold there: the job runs as uid 1001, and under `restricted` it has no capabilities and cannot use `sudo`.
What stands between the job and your node is the VM, so count on that and not on the profile.

## Nothing ships as a cluster default

Every entry is opt-in and applied on its own.
There is no aggregate kustomization that applies them all, and no entry carries the `actions-gateway.com/is-default-template` annotation.

That is a deliberate line rather than an oversight.
A `ClusterRunnerTemplate` marked as the cluster default applies to every `RunnerSet` that names no template, so shipping one as a default would silently hand a privileged pod shape to sets that never asked for it.
Marking a default is your decision; the resolution order is `templateRef`, then the gateway default, then the cluster-default annotation.

## Forking an entry

Two supported paths.

**Copy it.** Take `deploy/templates/<entry>/template.yaml`, rename the object, edit, and apply.
Simple, and you own the result including any future fix that lands upstream.

**Patch it with kustomize.** Keeps you on the shipped base, so an upstream fix reaches you on the next pull.

Read the next section before you write the patch.
It is the single most expensive thing to get wrong here, and it fails silently.

### A strategic-merge patch against a custom resource deletes list entries

kustomize decides how to merge a list from the OpenAPI schema of the type being patched.
It ships schemas for built-in Kubernetes types only, so for a `ClusterRunnerTemplate` it has none, and a strategic-merge patch degrades to an RFC 7386 JSON merge patch.
Under RFC 7386 a list is **replaced wholesale** rather than merged by key.

Concretely: this patch, which reads like it adjusts one field,

```yaml
patches:
  - patch: |
      apiVersion: actions-gateway.com/v2
      kind: ClusterRunnerTemplate
      metadata:
        name: kata-dind
      spec:
        podTemplate:
          spec:
            initContainers:
              - name: dind
                resources:
                  requests:
                    cpu: "3"
```

produces a `dind` container with *only* `name` and `resources`.
Its `image`, `restartPolicy: Always`, the entire capability set, the startup probe and the `volumeDevices` binding the block volume are gone.
`kubectl kustomize` prints this and exits **0**.
The pod then fails at admission or, worse, starts without the daemon the runner is configured to reach.
Measured on kustomize v5.8.1, as embedded in kubectl 1.36.

Scalars and maps are safe either way.
Lists are not, and `containers`, `initContainers`, `volumes` and `tolerations` are all lists.

There are two ways out.

**Option 1, JSON 6902.
What this repo uses, and the one to reach for.** A targeted op list needs no schema, so it cannot degrade:

```yaml
# my-overlay/kustomization.yaml
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - ../deploy/templates/kata-dind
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
        path: /spec/podTemplate/spec/nodeSelector
        value:
          node-role: builders
      - op: replace
        path: /spec/podTemplate/spec/initContainers/0/resources/requests/cpu
        value: "3"
```

The cost is that a JSON pointer carries a list index, so a patch survives on the base's ordering.
Pin what you depend on with a comment, or prefer the whole-map `op: replace` over a deep path when the base might reorder.

**Option 2, teach kustomize the schema.** Supply an OpenAPI document that declares the merge key, and strategic merge starts behaving the way it does for a `Deployment`:

```json
{
  "definitions": {
    "com.actions-gateway.v2.ClusterRunnerTemplate": {
      "type": "object",
      "properties": {
        "spec": { "type": "object", "properties": {
          "podTemplate": { "type": "object", "properties": {
            "spec": { "type": "object", "properties": {
              "initContainers": {
                "type": "array",
                "items": { "type": "object" },
                "x-kubernetes-patch-merge-key": "name",
                "x-kubernetes-patch-strategy": "merge"
              }
            }}
          }}
        }}
      },
      "x-kubernetes-group-version-kind": [
        { "group": "actions-gateway.com", "kind": "ClusterRunnerTemplate", "version": "v2" }
      ]
    }
  }
}
```

```yaml
openapi:
  path: crt-schema.json
```

Verified working under kubectl's embedded kustomize, with no standalone `kustomize` binary: the patch above then changes only `requests.cpu` and leaves the image, `restartPolicy`, capabilities, probe and `volumeDevices` intact, and strategic merges against built-in types in the same kustomization keep working.

**The trap in option 2, which has the same signature as the bug.** A custom schema *replaces* kustomize's built-in one rather than extending it, so a `$ref` into a built-in definition does not resolve.
Writing the obvious thing,

```json
"podTemplate": { "$ref": "#/definitions/io.k8s.api.core.v1.PodTemplateSpec" }
```

leaves the ref dangling, kustomize finds no merge key, and it falls straight back to wholesale replacement, silently, at exit 0.
That is indistinguishable from having written no schema at all.
Declare the merge keys inline on the paths you patch, as above, and confirm by rendering and diffing rather than by the exit code.

This repo stays on option 1 because option 2 means hand-maintaining a schema against a CRD that changes, and a schema that drifts fails open.

GAG's own end-to-end suite is the worked example for option 1: the overlays under `deploy/dogfood-e2e/overlays/` consume these bases and patch in their cluster specifics and nothing else.
`make template-library-check` rejects a strategic-merge patch against a `ClusterRunnerTemplate` in this repo, and compares each overlay's render against its base to catch a list that lost entries by any route.

## Sizing

The resource requests and limits in `kata-dind` and `privileged-dind` are measured, not guessed, but they are measured on **GAG's own end-to-end suite**: a compile-heavy runner driving a nested Kubernetes cluster inside the sidecar.
That is a plausible starting point for an image-building runner and a poor one for a job with a different shape.

Two things about the Kata entries do not transfer from ordinary pod sizing: CPU limits become the guest's vCPU count, and memory limits become the guest's entire RAM including page cache.
So keep a CPU limit on a Kata entry: `kata-plain` with its limit of 2 booted a guest with 3 vCPUs, and with the limit removed it booted one with 1, whatever the request said (Kata 3.32.0).
There is none of the burst-to-node headroom the privileged variant's requests-only CPU gets.
Add the `RuntimeClass` overhead (250m CPU, 160Mi) when you size nodes.

Re-measure for your workload: [Worker rightsizing](worker-rightsizing.md).

## What may be added to the library

Only what CI exercises.
A shipped golden template is an implicit claim that it works, so membership is gated on evidence rather than on plausibility:

- every entry is applied to a real API server on each integration run, which proves it satisfies the CRD schema and the v2 reserved-field validation rules;
- every entry but `plain` is additionally a base GAG's own dogfood cluster runs real jobs on, for every release candidate (`kata-plain`, `rootless-buildkit` and `rootless-dind` from `v2.3.0`).

`make template-library-check` reconciles the shipped set against the exercised set on every run of the local gate and in CI, in both directions. gVisor and sysbox are excluded for exactly this reason: they have no template-level coverage here, so shipping them would claim a validation that does not exist.

## Related

- [Running DinD workloads under Kata](kata-dind-workloads.md): the full Kata reference, including what GAG does and does not manage
- [In-runner image builds](in-runner-image-builds.md): the five build approaches and their security profiles
- [Tenant onboarding](tenant-onboarding.md): namespace marking, quotas, and the v2 object set
- [Worker rightsizing](worker-rightsizing.md): measuring your own numbers
