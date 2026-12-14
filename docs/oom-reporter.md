---
hide:
  - navigation
---

# oom-reporter: which memory limit killed the container

Kubernetes reports `OOMKilled` and exit code 137 whichever memory limit ran out: the container's own, the pod's, or the one all of a node's pods share.
So when a neighbour fills the node, the usual fix of raising the killed container's limit treats the wrong cause.
The oom-reporter is a Helm chart that writes onto the killed pod which of those limits ran out, as a pod condition and an Event.

<div class="gag-nest" markdown="0"><code>NodeLimit</code> The node's memory
<div class="gag-nest"><code>SliceLimit</code> A systemd slice above the pods
<div class="gag-nest"><code>PodsLimit</code> All of the node's pods
<div class="gag-nest"><code>PodLimit</code> The pod
<div class="gag-nest"><code>ContainerLimit</code> The container</div>
</div>
</div>
</div>
</div>

Each box is a cgroup with a memory limit of its own, and the reason names the box whose limit ran out.
Where the kubelet's alpha `QOSReserved` feature gate gives the pod's QoS class a limit, that limit sits between the pods' and the pod's, and a kill there also reads `PodsLimit`.
Without the optional kernel log reader, the two outer boxes both read `AbovePodsLimit`.

It is a chart of its own and stands alone.
It ships from the GitHub Actions Gateway repository, and it needs nothing of the gateway to run.

## What it writes on a pod

Here is the condition a pod got on GKE on 2026-12-13, when a test pod's container filled the memory its node's pods share ([the run](plan/q1475-node-fill-split.md#each-run), run 1):

```yaml
apiVersion: v1
kind: Pod
# metadata and spec left out
status:
  conditions:
  - type: oom.actions-gateway.com/<container-name>
    status: "True"
    reason: PodsLimit
    message: >-
      The memory limit that all pods of the node share ran out, or that of those
      of this pod's QoS class. It ended at 2026-12-13T20:19:32Z, container ID
      e64429f6868f4fb3f792e199902783d62afd079b18f6cc0fac1f57771545fe6c.
    lastTransitionTime: "2026-12-13T20:19:35Z"
  # the pod's other conditions left out
```

The condition's type is the reporter's domain, `oom.actions-gateway.com`, then the killed container's name, so each container of a pod keeps its own answer.
This pod's container was named `fill`, so its condition's type was `oom.actions-gateway.com/fill`.
Beside it is an Event on the pod with the reason `OOMPodsLimit`, whose message is the condition's first sentence after `Container fill:`.
The Event outlives the pod, until it expires after an hour by default.

In v2.1.0 the message offers the pod's QoS class as a second possibility.
The kubelet gives a QoS class a memory limit only with its alpha `QOSReserved` feature gate on, so on a default node a `PodsLimit` is the limit all of the node's pods share.

### The reasons a condition can give

| Reason | What ran out |
|---|---|
| <code class="gag-nowrap">ContainerLimit</code> | The container's own memory limit |
| <code class="gag-nowrap">PodLimit</code> | The pod's own limit, set in `spec.resources` |
| <code class="gag-nowrap">PodsLimit</code> | The limit all of the node's pods share, or, where the kubelet's alpha `QOSReserved` feature gate sets one, that of the pods of the pod's QoS class |
| <code class="gag-nowrap">AbovePodsLimit</code> | Memory above the node's pods: a systemd slice's limit or the node's memory |
| <code class="gag-nowrap">SliceLimit</code>, <code class="gag-nowrap">NodeLimit</code> | Which of those two it was, when the optional kernel log reader is on |
| <code class="gag-nowrap">Unknown</code> | The counters do not say |
| <code class="gag-nowrap">NoAgent</code> | Nothing measured the kill: no agent runs on the pod's node |

With the kernel log reader on, a kill the counters missed can also read `LogContainerLimit`, `LogPodsLimit` and so on: the limit as the kernel's own log line names it.
A kill that ended no container, such as a build's child process, gets an `OOMProcessKilled` Event and no condition.

## What it cannot tell you

- **Which pod caused the kill.** It names the limit that ran out, not whose memory filled it.
  A `PodsLimit` says to look at the node's other pods, not which one.
- **`NodeLimit` has never been observed.** No kill of a node's whole memory has been reproduced anywhere, so that reason rests on reading the kernel's source rather than on a kill seen.
- **A kill that leaves the container running often reads `Unknown`.** The kernel can kill one process of a container and leave the rest running.
  In recordings from GKE replayed through the reporter's rule, of eight such kills of a metrics collector, six read `Unknown`, one `PodsLimit`, and one got no answer.
- **A kill while its own agent is down.** On a node filled by many small processes, the 2.1.0 chart's agent is killed before the job it would report on: in 3 of 3 such fills on GKE, both of its containers died first.
  The job's kill then read `LogPodsLimit` from the kernel log reader, and with that reader off, the counters cannot place a kill made while the agent was down ([the run](plan/q1475-node-fill-split.md#what-else-died-and-what-the-reporter-lost)).

## Where it has run

Every kill it has read so far was made on purpose to test it.
Nobody outside the project is known to run it.

| Where | Kernel | What was shown |
|---|---|---|
| kind, in the repository's CI | 6.12.76 | A kill at each of four limits, container, pod, pods and above the pods, reads the right condition and Event, on every merge that changes the reporter |
| GKE, Container-Optimized OS, 2026-12-07 | 6.12.105+ | Four kills at a container's own limit read `ContainerLimit`, and one by a neighbour read `PodsLimit`, each within 6 seconds |
| GKE, Container-Optimized OS, 2026-12-13 | 6.12.114+ | A fill by one process read `PodsLimit`. Three fills by many small processes killed the agent first, as above |

On GKE nodes running Ubuntu 24.04 (kernel 6.8.0-1064-gke), thirteen kills' counters were recorded and replayed through the reporter's rule, without the agent running.
It has not run on EKS, AKS, any other managed Kubernetes, or any node with a container runtime other than containerd.
It needs Kubernetes 1.35 or later and cgroup v2, and does not support cgroup v1.
GKE Autopilot is expected to refuse the agent's host mount.

## What it installs, and what it may do

| Part | What it may do |
|---|---|
| Agent, a pod on every node | Reads `/sys/fs/cgroup` through a read-only `hostPath`, as a non-root user with no capabilities, and writes one ConfigMap for its node |
| Controller, one pod | Writes conditions of its own domain and Events on pods in the namespaces you list, and nothing else of a pod |
| Four admission policies | Three ValidatingAdmissionPolicies hold each part to less than its RBAC grants, and one refuses anyone but the controller a write of its conditions. No value turns them off |
| Kernel log reader, off by default | A second container in each agent's pod. Runs as root with `CAP_SYSLOG` alone and no token, and so can read the node's whole kernel log, every tenant's process names in it included |

The agent's host mount means its namespace must allow the Pod Security level `privileged`, so give it a namespace of its own that tenants cannot use.

What each part requests, from the chart's defaults:

| Container | Requests | Memory limit |
|---|---|---|
| Agent, per node | 50m CPU, 64Mi | 128Mi |
| Kernel log reader, per node | 10m CPU, 32Mi | 64Mi |
| Controller | 20m CPU, 64Mi | 256Mi |

What they actually use has not been measured.

## Try it

Pick the namespaces whose pods it should watch, then:

1. Make its namespace, at the Pod Security level `privileged`:

    ```bash
    kubectl create namespace oom-reporter
    kubectl label namespace oom-reporter pod-security.kubernetes.io/enforce=privileged
    ```

2. Label one node for the controller, one that does not run untrusted workloads:

    ```bash
    kubectl label node <node> node-restriction.kubernetes.io/oom-reporter=controller
    ```

3. Install the 2.1.0 chart, pinned to its image's digest, listing the namespaces to watch:

    ```bash
    helm install oom-reporter oci://ghcr.io/actions-gateway/charts/oom-reporter --version 2.1.0 \
      --namespace oom-reporter --rollback-on-failure \
      --set "namespaces={team-a,team-b}" \
      --set image.digest=sha256:898ac2ea02a357d5e9e2cc0723ac325a709302e1e01a3bfae139da98d16a6270
    ```

    On Helm 3, write `--atomic` for `--rollback-on-failure`.
    On kind, add `--set agent.podsRoot=kubelet.slice/kubelet-kubepods.slice`, since kind's kubelet keeps its pods there rather than in `kubepods.slice`.

4. After a container in one of those namespaces is killed for memory, read its condition:

    ```bash
    kubectl get pod <pod> -n <namespace> \
      -o jsonpath='{.status.conditions[?(@.type=="oom.actions-gateway.com/<container>")]}'
    ```

The [chart's README](../charts/oom-reporter/README.md) covers what these steps leave out: node pools that cannot carry the controller's label, the values, and what an install that fails partway leaves behind.

## Where to read more

- [Which memory limit killed a container](operations/oom-reporter.md) is the reference for running it: every reason in full, the kernel log option, and what GitHub Actions Gateway does with the answer.
- [The design](plan/q1403-oom-kill-reporter.md) records what it reads, who holds which grant, and each reading on kind and GKE.
- [The node-fill run](plan/q1475-node-fill-split.md) records the GKE fills of 2026-12-13 that the page cites.
