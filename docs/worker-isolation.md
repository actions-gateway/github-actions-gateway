---
hide:
  - navigation
---

# Choosing worker isolation: Kata, Docker-in-Docker, or neither

Every CI job runs code nobody on your team reviewed line by line: dependencies, third-party actions, and on a public repository, a stranger's pull request.
Assume some job will escape its container eventually, and ask what the escape reaches and what it costs to make that smaller.
GitHub Actions Gateway (GAG) ships one worker shape for each answer, as entries in its [runner template library](operations/runner-template-library.md), and this page sets out what each one buys, what it costs, and what it cannot run.

## Which shape fits

Start from what the jobs do, then from what the nodes can do.

```mermaid
%%{init: {"flowchart": {"rankSpacing": 26, "nodeSpacing": 24, "wrappingWidth": 280}}}%%
flowchart TD
    plain["plain<br>no daemon"]
    kplain["kata-plain<br>no daemon, in a micro-VM"]
    rootless["rootless-buildkit<br>no daemon"]
    kata["kata-dind<br>Docker in a micro-VM"]
    rdind["rootless-dind<br>Docker without root on the node"]
    q7(["Does it need kind, or root<br>on the node itself?"])
    priv["privileged-dind<br>on an isolated node pool"]
    q1(["Does the job need<br>a Docker daemon?"])
    q2(["Is the daemon only<br>for building images?"])
    q3(["Can the job run in a VM?<br>no host kernel modules or devices,<br>GPUs passed through whole"])
    q4(["Can your nodes boot one?<br>nested virtualization or bare metal"])
    q5(["Can your nodes boot a VM,<br>and can the job run in one?"])
    q6(["Does it build code from<br>strangers, on nodes that<br>can boot a VM?"])
    q1 -- no --> q5
    q5 -- yes --> kplain
    q5 -- no --> plain
    q1 -- yes --> q2
    q2 -- yes --> q6
    q6 -- no --> rootless
    q6 -- yes --> kata
    q2 -- "no: kind, compose,<br>container: or services:" --> q3
    q3 -- yes --> q4
    q3 -- no --> q7
    q4 -- yes --> kata
    q4 -- no --> q7
    q7 -- no --> rdind
    q7 -- yes --> priv
    style kata stroke-width:3px
```

| Shape | An escape reaches | What it costs you | What it cannot run |
|---|---|---|---|
| `plain` | the node's kernel, through a container with no added capabilities and the security defaults of GAG's per-tenant controller stamped on | nothing beyond a normal pod | anything that needs a Docker daemon: `kind`, `docker compose`, and a job's `container:` or `services:` |
| `kata-plain` | a throwaway guest kernel inside a KVM micro-VM, not the node | nested-virtualization nodes, a Kata install, and the VM's reserved CPU and memory ([below](#what-kata-costs)) | what `plain` cannot run, and what [no VM can](#where-kata-cannot-run) |
| `rootless-buildkit` | the node's kernel, through a container that may also create user namespaces and mount inside them | two security profiles installed on the nodes, and a builder sidecar per worker | anything but image builds that needs a Docker daemon |
| `kata-dind` | a throwaway guest kernel inside a KVM micro-VM, not the node | nested-virtualization nodes, a Kata install, a block volume per worker, and a larger pod ([below](#what-kata-costs)) | anything on GKE Autopilot, most AMD and Arm machine families, or most of EC2, and GPU jobs on managed cloud nodes ([below](#where-kata-cannot-run)) |
| `rootless-dind` | the node's kernel, as an unprivileged user, through a container that may also create user namespaces and mount inside them | Kubernetes 1.35, two security profiles and a device plugin on the nodes, and usually one warm node ([below](#what-rootless-docker-costs)) | `kind`, and anything that needs root on the node |
| `privileged-dind` | the node, as root: every pod on it, the kubelet's credential, and the node's cloud identity | a node pool sized and locked down on the assumption it will be lost ([below](#what-privileged-dind-costs)) | nothing, which is the reason it exists |

The highlighted path is the one GAG's own end-to-end CI takes: it builds a `kind` cluster inside a `kata-dind` worker on every release candidate, with no `privileged: true` container anywhere in the pod.

## What Kata costs

Kata Containers runs each worker pod in its own lightweight virtual machine, so the job gets a kernel of its own.
The boot is the small part of the cost.
On GAG's dogfood nodes (GKE `c2-standard-4` with nested virtualization, Kata 3.32.0 on QEMU), a Kata pod reached `Ready` in about 3 seconds against about 1 for the default runtime, and `kind create cluster` took 58 seconds from a cold image cache and 43 warm ([measured setup](operations/kata-dind-workloads.md#caveats-and-limitations)).

The larger costs are in capacity and setup.
Either Kata shape pays these:

- **Every pod reserves 250m CPU and 160Mi of memory** for the VM itself, on top of what its containers ask for.
  The scheduler and the namespace `ResourceQuota` both charge it, and so does GAG's own quota gate.
- **The guest gets only what its limits allow.** A VM cannot burst into the node's spare capacity the way a container can, so the shipped `kata-dind` sizes the guest at 8 vCPU and 12Gi across the runner and the daemon, which fits one worker on an 8-vCPU node.
  Those numbers come from GAG's own end-to-end suite, so [re-measure them for yours](operations/worker-rightsizing.md).
- **Nested virtualization costs CPU.** Google [documents](https://docs.cloud.google.com/compute/docs/instances/nested-virtualization/overview) a penalty of 10% or more for CPU-bound work, and potentially more for I/O-bound work.
  GAG has not measured what the micro-VM adds to a full job on its own suite against the same job under `privileged-dind`, so treat the 10% as the vendor's figure, not ours.

`kata-dind` pays two more, for the Docker daemon:

- **Every worker gets a 100Gi block volume** for Docker's storage, created and deleted with the pod.
  Docker cannot use its normal storage driver on the filesystem Kata hands a guest, so the volume is not optional, and your default StorageClass has to support `volumeMode: Block`.
- **The namespace still needs the `privileged` Pod Security level.** The daemon needs capabilities that only act on the guest kernel, but Pod Security Admission cannot see the VM, so it rejects the pod at `baseline`.
  Tenants can write their own worker templates, but GAG's admission check holds a tenant's template to `baseline` whatever the namespace allows, so this shape can only come from a cluster-wide template the platform team owns.

## Where Kata cannot run

Two things have to hold: the job has to work inside a VM, and the nodes have to be able to boot one.

Most jobs work inside a VM unchanged, because the guest is a full Linux kernel.
The exceptions are jobs that load host kernel modules or need a specific host device, which need extra Kata configuration if they work at all, and GPU jobs.
Kata does support GPUs: NVIDIA's GPU Operator passes whole NVIDIA GPUs through to Kata VMs.
It needs Access Control Services (ACS) and IOMMU enabled in the BIOS, no NVIDIA driver on the host, and every GPU on the node given over to Kata, and it does not support vGPU or a fraction of a GPU ([NVIDIA's guide](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/deploy-kata-containers.html), read 2026-08-08).
A managed cloud node pool exposes none of those settings, so in practice that means hardware you control, and it means NVIDIA: neither Kata nor gVisor has an upstream path for AMD GPUs ([detail](plan/gpu-and-accelerated-ci.md#the-collision-with-the-security-goal)).

On the node side, Kata needs the `/dev/kvm` device, which on a cloud means nested virtualization or bare metal.
That rules out more clusters than it sounds like:

- **GKE Autopilot** does not allow nested virtualization at all.
- **On GKE Standard, E2, C2D and N2D are out.** The API took the flag on A2, A3, C2, C3, C4, C4D, C4N, G2, H3, H4D, N1, N2, N4, N4D, Z3 and M4 when GAG checked on 2026-08-02.
  Google's written rules disagree with the API at the margins, so check the family you plan to use with the API before you buy capacity for it.
- **On EC2 it is Intel only.** AWS listed sixteen families on 2026-08-12, every one of them an Intel family from the 7th and 8th instance generations, with no AMD, Graviton, P or G family among them.
  Anything else means a `.metal` instance.

If your nodes or your jobs fall outside these limits, start from `rootless-dind`, and use `privileged-dind` only for the jobs that fail on it.

## What rootless Docker costs

`rootless-dind` runs the Docker daemon as an ordinary user, in a pod whose root is not root on the node.
In GAG's trial a container the job started with `--privileged` could change a node-wide kernel setting and read the node's kernel log under `privileged-dind`, and could do neither under this shape.
The kernel is still shared, so a job that exploits a kernel bug reaches the node, and Kata is the stronger boundary wherever it runs.

The cost is in what the nodes have to provide:

- **Kubernetes 1.35 or later.** Older versions refuse the pod.
- **An installer on the nodes**, for two security profiles looser than the defaults and a device plugin.
- **One warm node in the pool, on most clusters.** An autoscaler cannot see in advance that a new node will offer the device the worker asks for, so a pool at zero may stay there ([why](operations/runner-template-library.md#a-pool-at-zero-nodes-may-never-start)).
  Every other shape here can start from an empty pool.

## What privileged DinD costs

`privileged-dind` runs the same Docker daemon with full access to the node's kernel, so plan for a job escaping to the node, whoever wrote the workflow.
A trusted repository still pulls third-party actions and dependencies, and a workflow pushed with a stolen token runs as its author.

An escape reaches every pod on the node and the Secrets mounted into them, the kubelet's credential, the container runtime, and the node's cloud identity, which the pod network's metadata block does not cover once the process is on the host.
So the cost is a node pool built to hold as little as possible: a minimal node service account, Workload Identity, a taint and a node selector that keep the controllers off it, and one pool per tenant.
[Running `privileged-dind`](operations/runner-template-library.md#running-privileged-dind-assume-the-node-is-lost) walks each step.

Keep fork pull requests off it.
A `pull_request` run uses the fork's copy of the workflow file, so a fork can name any runner label it likes, and GitHub has no setting that refuses a job because it came from a fork.
GAG refuses fork jobs on every runner set by default, and that default should never be relaxed on a privileged set ([why](operations/security-operations.md#fork-pull-requests-choose-their-own-runner-label)).

## What running without a daemon costs

`plain` and `kata-plain` are the shapes that keep the security defaults the Actions Gateway Controller (AGC) stamps on every worker: non-root, a numeric user, the default seccomp profile, and under the `restricted` profile no privilege escalation and no capabilities at all.
`plain` costs nothing to run.
Inside a Kata guest the seccomp profile is set but [filters nothing](operations/runner-template-library.md#kata-plain-and-kata-dind), so `kata-plain` rests on the VM there.

The cost is in what the jobs give up.
Nothing under either can start a container.
That excludes `kind`, `docker compose`, and every job that uses `container:` or `services:`, because GAG runs one pod per job and those steps need a daemon inside it.

Building images does not need one.
`rootless-buildkit` runs the builder as an unprivileged sidecar in a namespace at Pod Security `baseline`.
The builder needs two profiles looser than the defaults, which a cluster admin [installs on the nodes](operations/runner-template-library.md#rootless-buildkit); the runner container beside it keeps the same defaults as `plain`.

If most of your jobs are tests, lint and deploys, that trade is free, and the daemon shapes only need to exist for the jobs that build or test containers.

## What none of them cover

A sandbox bounds the kernel, not the network.
Measured on GKE, the cloud metadata server answered from inside a Kata guest, so Workload Identity or an equivalent metadata block is a prerequisite for every shape, Kata included ([the rationale](operations/kata-dind-workloads.md#the-security-rationale)).
Running an external contributor's pull request also wants egress narrowed to GitHub, DNS and an in-cluster registry mirror, which GAG ships as [the tight-egress posture](operations/kata-dind-workloads.md#untrusted-pull-requests--the-tight-egress-posture) and measures on every run of its Kata lane.

GAG does not install Kata, register `RuntimeClass` objects, or mark any template as the cluster default.
Those are cluster decisions, and making one the default is a single annotation on the template once your nodes can run it.
It also never falls back from one shape to another on its own: a Kata worker that cannot schedule stays pending rather than quietly becoming a privileged one.

gVisor and Sysbox are the other sandboxes people ask about.
Neither has run a job on a GAG cluster, so neither ships as a template ([worker isolation design](design/appendix-b-worker-isolation.md)).
