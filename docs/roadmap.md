---
hide:
  - toc
---

# Roadmap

This page is about what GitHub Actions Gateway (GAG) does **not** do yet.
For what it does today, see [Features](features.md) for every shipped capability, with a link to the doc that explains it, and [Why GAG?](why-gag.md) for the capability-by-capability comparison against Actions Runner Controller (ARC).

GAG is **generally available and installable from the GitHub Container Registry (GHCR)**; the [releases page](https://github.com/actions-gateway/github-actions-gateway/releases) names the current version.
It is Apache-2.0, vendor-neutral, and built for one outcome: real operators running multi-tenant self-hosted runners in real clusters.
There is no paid tier and no commercial roadmap, so the plan below is about capability and adoption, not revenue.

It is a direction-of-travel snapshot, not a dated commitment.
Priorities move with what adopters actually hit first, so the surest way to influence what comes next is to [open an issue](https://github.com/actions-gateway/github-actions-gateway/issues) describing your setup.
Every open item, in priority order, is in the [working backlog](https://actions-gateway.com/dev/STATUS/).

## In progress / near-term

What lands here is scoped work, none of it waiting on an outside signal.
Anything that waits on demand, on an unbuilt prerequisite, or on hardware sits under [Exploring / longer-term](#exploring--longer-term) with the event that revives it.
Some of it is planned for a named release, and a pill beside the title says which.
That is what we intend, and it can change; the pill is read from the backlog rather than typed here, so it changes with the plan.
No pill means no release is decided for that item yet.


- **[Flaky-job detection, and acting on which memory limit killed a runner](design/appendix-g-future-enhancements.md#g17-opt-in-auto-retry-for-flaky-jobs-beyond-disruptions)** <!-- q:Q1408 --> A job the cluster disrupts already [re-runs itself](operations/troubleshooting.md#which-disruptions-auto-re-run-a-job-and-which-never-do); a flaky failure does not.
  Detection counts flaky jobs per runner set, and a [node reporter](operations/oom-reporter.md) names which memory limit killed a runner.
  Next, a job killed at the limit all pods share, through no fault of its tenant, is re-run.

- **[Install without copying image digests](operations/install.md)** <!-- q:Q1354 --> The install command carries four image digests that an operator copies from the docs, and a version bump that misses them installs the previous release's images.
  The published chart will carry its own.

- **[Retire a renamed runner set's scale set automatically](operations/security-operations.md#retire-a-scale-set-when-its-runner-set-is-renamed-or-deleted)** <!-- q:Q1344 --> Renaming or deleting a runner set leaves its scale set at GitHub, where the next tenant to claim the name receives its queued jobs.
  Today an operator drains and deletes it by hand; the controller will do both.

- **[Two more hardened worker templates](operations/runner-template-library.md)** <!-- q:Q1369,Q1370 --> One runs a job in a Kata micro-VM without a Docker daemon, and one builds images with rootless BuildKit.
  Each ships once a measurement shows it runs under the pod security profile it is meant for.


## Exploring / longer-term

Directions we expect to pursue as demand and validated evidence accumulate.
These are intentionally unscheduled.
Each waits on a real operator need, a measured limit, or a gating release before it becomes scheduled work.

- **[Validate GHES against a real appliance](plan/arc-parity.md#where-arc-is-actually-ahead)** <!-- q:Q765 --> Both GitHub Enterprise Server (GHES) capabilities ship marked untested against real hardware: the appliance-addressing path and the private-CA bundle.
  They are believed correct and unproven, which is not the same thing.
  Waits on access to an appliance.

- **[Pod-per-step `container:` and `services:` without Kata](design/appendix-d-alternatives-considered.md#d15-pod-per-step-container-execution-arcs-containermode-kubernetes)** <!-- q:Q998 --> Docker-in-Docker under Kata is the answer today, and Kata needs nested virtualization that GKE Autopilot and most AMD, Arm and GPU instances cannot provide.
  ARC's own mechanism is declined permanently: it needs a Kubernetes API token inside the pod running your workflow.
  A broker-mediated design keeps that invariant, and waits on demand.

- **Controller horizontal scaling / high availability.** <!-- q:Q169 --> The per-tenant controller runs [one replica by design](design/02-architecture.md): the session registry is in-memory, and HA comes from GitHub redelivering an unacquired job.
  Distributed session state would enable multi-replica HA if a single controller becomes a measured bottleneck.
- **[Bring-your-own proxy TLS certificate](plan/v2-api.md#deferred-out-of-the-critical-path)** <!-- q:Q174 --> Supply the proxy's certificate from your managed PKI or Vault instead of the self-signed default the Gateway Manager Controller (GMC) issues.
  (The autoscaler half has shipped: `managedAutoscaling: false` hands the pool to KEDA, VPA, or a custom HorizontalPodAutoscaler.)
- **[First-class GPU runner support](design/appendix-e-capacity-planning.md)** <!-- q:Q216 --> Priority tiers and the [`NodeShare` sizing profile](operations/worker-rightsizing.md) already carry the GPU cases, but GPU Operator / Node Feature Discovery awareness, and `nodeSelector` / toleration / `RuntimeClass` conventions that make a GPU runner set feel native, wait on a concrete GPU workload to design against.
- **[Multi-node GPU jobs](design/appendix-e-capacity-planning.md)** <!-- q:Q718 --> One job needing several co-scheduled workers in one NVLink or InfiniBand domain is a different problem from one job needing one GPU: capacity is a single integer to GitHub, and a gang requirement is a placement predicate rather than a count.
  Waits on a real multi-node workload, and would interact with Kueue or Volcano.
- **[A warm worker pool](design/appendix-g-future-enhancements.md#g12-warm-worker-pool-minidleworkers)** <!-- q:Q268 --> An opt-in pool of idle pods per runner set, for teams that still hit pod-schedule latency after image pre-pull and caching.
- **[gVisor validation](plan/milestone-5.md)** <!-- q:Q15 --> The `runtimeClassName` path is [validated end-to-end with Kata](operations/kata-dind-workloads.md); gVisor is documented but unproven on a real cluster.
  It waits on an operator who wants lightweight syscall filtering for compute-only, non-Docker-in-Docker jobs, since Kata already covers the DinD case.
- **[SPIFFE / SPIRE workload identity](plan/v2beta1.md#workload-identity-a-different-config-vault-first)** <!-- q:Q214 --> A keyless, SPIRE-backed signer slots behind the [existing signer interface](design/05-security.md#57-workload-identity-the-no-pem-delegation-model) alongside the deferred cloud-KMS providers, for operators who want no GitHub App private key anywhere.
- **An Operator Lifecycle Manager bundle.** <!-- q:Q217 --> [Helm-only](operations/install.md) is the deliberate install stance; an OperatorHub catalog entry waits on OpenShift demand.
- **A published benchmark and case study.** <!-- q:Q198 --> Real GitHub-at-scale numbers behind the [cost model](design/appendix-f-cost-model.md), which needs a funded scale run rather than a local cluster.

The item below is an opt-in addition to the [per-tenant proxy](design/network-architecture.md), shelved because no demand is recorded against it.

- **[Per-tenant proxy rate limiting](design/appendix-g-future-enhancements.md#g2-proxy-enforced-per-tenant-rate-limiting)** <!-- q:Q565 --> A token bucket at the proxy, so one looping tenant is slowed before it reaches GitHub's ceiling; today the only feedback is a 429 and Actions Gateway Controller (AGC) backoff.
  Per-pod state, since global limits would need a shared backend.

## How priorities are set

GAG's success metric is **external operators running it and telling us what breaks**, not stars or downloads.
That feedback drives the ordering above far more than any internal plan.
If something here is in your way, or missing entirely, [open an issue](https://github.com/actions-gateway/github-actions-gateway/issues).
That is the fastest way to move it up.

The page above is the adopter-facing summary.
The day-to-day ordering behind it is the **[working backlog](https://actions-gateway.com/dev/STATUS/)**: every open item, filterable by label, status, and size.
It tracks the unreleased `main` branch, so it is published only on the `dev` version of this site and carries no commitment: rows are added, reordered, and deleted as work lands.
