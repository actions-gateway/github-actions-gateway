# oom-reporter

Says on a pod which memory limit ran out when one of its containers was killed for memory.
`OOMKilled` alone does not: the kubelet shows it for the container's own limit, the pod's, and the one all pods on the node share.
A kill for the node's own memory is expected to read the same, though none has been reproduced.

It stands alone.
It needs nothing of the actions-gateway charts, and they neither contain it nor need it.
New to it?
[The oom-reporter's page](https://github.com/actions-gateway/github-actions-gateway/blob/main/docs/oom-reporter.md) says what it tells you, where it has run, and what it cannot tell.

## What a pod gets

A condition of type `oom.actions-gateway.com/<container>`, and an Event with the same words under `OOM<reason>`:

| Reason | What ran out |
|---|---|
| `ContainerLimit` | The container's own memory limit, or those of the pod's containers together |
| `PodLimit` | The pod's own limit (`spec.resources`) |
| `PodsLimit` | The limit all of the node's pods share, or, where the kubelet's alpha `QOSReserved` feature gate sets one, that of the pods of the pod's QoS class |
| `SliceLimit` | The limit of a cgroup above the node's pods, such as a systemd slice |
| `NodeLimit` | The node's memory as a whole |
| `AbovePodsLimit` | Memory above the node's pods that could not be placed. Without `kernelLog.enabled`, every kill above the pods reads so |
| `Unknown` | Not known from the counters. The condition's status is `Unknown` |
| `NoAgent` | Not known: no agent runs on the pod's node. The condition's status is `Unknown` |

The reason names the limit, and not whose memory it was: a job and its neighbours can each fill the limit all pods share, or the node.

A kill that ended no container, such as a build's child process, gets the Event `OOMProcessKilled` alone.

## What runs, and what each may do

| | Agent, on every node | Controller, one |
|---|---|---|
| Reads | `/sys/fs/cgroup`, read-only | The reports, and pods in the namespaces you list |
| Writes | Its node's report, one ConfigMap in this namespace | Pod conditions of its own domain, and Events, in the namespaces you list |
| Runs as | Not root, no capability, read-only root filesystem, a `hostPath` volume | The same, with no `hostPath` |

With `kernelLog.enabled`, the agent's pod has a second container, which reads the kernel's log and writes nothing but numbers to the agent: the node's uid 0 in the agent's group with `CAP_SYSLOG` alone, no token, no `hostPath`.

Three ValidatingAdmissionPolicies hold each to less than its RBAC grants, and no value turns them off.
An agent writes only the report of the node its token names, and that holds no label, no annotation and no other data.
The controller makes nothing but reports, changes nothing of a pod but conditions of its own domain, and its Events carry only its own reasons.
The policies on the controller are evaluated for every write of a pod's status and every Event in the cluster, by one comparison of the writer's name that refuses nobody else.

A fourth policy holds everyone else: in the namespaces you list, or every namespace under `allNamespaces`, a write of a pod's status by anyone but the controller is refused if it adds, changes or removes a condition of the controller's domain.
It is evaluated only for a pod that has such a condition, or a write that would give it one; the kubelet's own writes keep them, and pass.
Its binding carries the label `oom.actions-gateway.com/condition-guard: "true"`, by which a gateway can tell the conditions are the controller's alone.

## Install

**Give it a namespace that tenants cannot use**, at the Pod Security level `privileged`, which the agent's `hostPath` needs.
Whoever has `edit` in a namespace can act as its service accounts.

```bash
kubectl create namespace oom-reporter
kubectl label namespace oom-reporter pod-security.kubernetes.io/enforce=privileged
```

**Keep the controller off nodes that run tenants' jobs**, where a job that escapes its sandbox could take its token.
By default it needs a node with a label that a kubelet may not set on its own node:

```bash
kubectl label node <a platform node> node-restriction.kubernetes.io/oom-reporter=controller
```

Where your node pools cannot carry such a label, set `controller.placement=Taints`, and keep a taint on every pool that runs tenants' jobs.

**Set the pods' root for your nodes' cgroup driver** (`agent.podsRoot`, below).
The agent exits and says so where it is not there.

```bash
helm install oom-reporter oci://ghcr.io/actions-gateway/charts/oom-reporter --version <version> \
  --namespace oom-reporter --rollback-on-failure \
  --set "namespaces={team-a,team-b}"
```

**The published chart carries its image's digest**, so pass none.
From a source checkout, or a chart older than 2.3.0, add `--set image.digest=sha256:<digest of the release's oomreporter image>`.
A digest you set replaces the chart's and stays through later upgrades; the notes Helm prints warn of it, unless `image.repository` is changed too.
An upgrade from a chart older than 2.3.0 has to [clear the stored one once](https://github.com/actions-gateway/github-actions-gateway/blob/main/docs/operations/upgrade.md#action-required-if-your-helm-release-stores-image-digests-clear-them-once).

**Keep `--rollback-on-failure`** (`--atomic` in Helm 3).
Helm makes the admission policies last, after the grants and the pods, so an install that fails there leaves the grants without them.
It also waits for every pod to be ready, and takes the install back where one is not within five minutes: no node has the label, or an agent exits for its pods' root.
Read the agents' logs before that.
The controller does nothing until the policies refuse it, and no agent has a report to write until it does.
One whose controller keeps exiting with `the admission policies are not in force` is such an install: uninstall it, since until then the grants are all that holds a token of either component.
One that says it `cannot tell` was not answered, or was refused by something else, and says what: `networkPolicy.apiServerCIDRs` that do not hold the API server, for one.
It looks once, as it starts, and for the policy on the reports alone: it does not see one of the others missing, or any deleted later.

**A namespace it may not read is left out**, and the others are not.
Whoever administers a tenant's namespace can delete its RoleBinding, and deleting the namespace does the same.
The controller's log names it, and it is taken in within five minutes of being readable.

The chart requires Kubernetes ≥ 1.35 and cgroup v2.
`helm template` has no cluster to ask, so it checks the first against the version Helm was built for: pass `--kube-version <your cluster's version>` where that is older.

**Anything that labels or annotates every ConfigMap**, such as a mutating webhook, has each report refused, and the tool says nothing.
Leave this namespace out of it.

**An upgrade stops at a node whose agent exits**, since the agents are replaced one at a time, and leaves the others' as they were.

**The 2.2 chart passes the log reader its socket as `-socket`**, the name the 2.1 image takes, so a chart and an `image.digest` upgraded at different times both work.
The 2.2 image calls it `-log-socket` and still takes `-socket`; the chart moves to the new name in 2.3.

**Uninstalling leaves** the `oom-report-` ConfigMaps, the node labels, the namespace, and the conditions of the pods there are.
A node that is replaced comes without the label, and the controller is Pending until one has it.
Set it again, by hand or by a controller of yours that writes Nodes: a kubelet may not be given it, so a pool that passes its labels to the kubelet makes nodes that do not start.
Where nothing can, use `controller.placement=Taints`.

**A change of the cluster's encryption keys** that rewrites every stored ConfigMap is refused on the reports, as any other writer is.
Delete the `oom-report-` ConfigMaps before it, and the controller makes them again.

## Why the agent is node-critical

When a node's pods fill the memory they share, the kernel kills the process with the highest score: its resident memory, plus its `oom_score_adj` thousandths of that limit.
The kubelet sets `oom_score_adj` from a pod's QoS class and not from its priority, with one exception: a pod whose class is `system-node-critical`, by that name, gets the −997 of a `Guaranteed` pod.
A `Burstable` container gets 1000 less a thousand times its memory request over the node's memory, so one that requests 64Mi on a node reporting 15.6 GiB, as a 16 GB machine does, gets 996, and is killed before any job that requested more.

That was the agent in `v2.1.0`: when a pod of many small processes filled a node, the kernel killed the agent and its log reader before it killed the job's runner, and the runner's kill read `LogPodsLimit` or `Unknown` where it would have read `PodsLimit`.
With `agent.priorityClassName: system-node-critical`, both of the agent's containers are the last of the node's pods' processes to be killed.
The class also keeps the kubelet from evicting the agent for the node's memory or disk, and has the scheduler preempt another pod where a node has no room for it.

| Setting | Kill order when the pods fill their memory | Kubelet eviction | Scheduling |
|---|---|---|---|
| `system-node-critical`, the default | Last | Never evicted | Preempts any pod below it |
| Another PriorityClass | As with none: by request, so among the first | Ranked by its value | Preempts by its value |
| None, with CPU and memory requests equal to limits on both containers (`Guaranteed`) | Last | Evicted after pods over their requests | Preempts nothing |
| None, as in `v2.1.0` | Among the first | Ranked with every other pod | Preempts nothing |

**Where your cluster refuses the class** to this namespace by a policy of its own, the third row is the way to keep the kill order: set `agent.priorityClassName=""`, and give `agent.resources` and `kernelLog.resources` a CPU limit equal to the request and a memory request equal to the limit.
The agent is then held to that CPU, and killed at its own memory limit with no room above its request.

The controller is left without a class.
It runs where no tenant's job does, and a controller that restarts answers from the reports the agents kept, late by its restart.
`controller.priorityClassName` takes `system-cluster-critical` where you want it kept from eviction; that class does not change its kill order, and `Guaranteed` resources do.

Whoever can create a pod in the release's namespace can give it either class while the quota is there.
That namespace already admits `privileged` pods, so it is one tenants must not be able to use.

## Values

| Key | Default | Description |
|---|---|---|
| `namespaces` | `[]` | Namespaces whose pods are read and written to. Required, unless `allNamespaces` is set, and none the release's own. |
| `allNamespaces` | `false` | Every namespace instead, by a ClusterRole. Whoever takes over the controller can then read every pod spec in the cluster. |
| `image.{repository,tag,digest}` | `ghcr.io/actions-gateway/oomreporter`, `""`, the release's (`""` in the source tree) | The one image both run. Rendering fails without the digest, unless `allowFloatingImageTags=true`. |
| `imagePullPolicy` | `IfNotPresent` | Pull policy of both. |
| `imagePullSecrets` | `[]` | Pull Secrets in the release's namespace. |
| `allowFloatingImageTags` | `false` | Dev and test only: render `image.tag` where you set no digest. Setting `image.tag` or `image.repository` with it leaves out the digest the published chart carries. |
| `agent.podsRoot` | `kubepods.slice` | The kubelet's cgroup of all pods, below `/sys/fs/cgroup`. `kubepods.slice` for the systemd driver, `kubepods` for cgroupfs, `kubelet.slice/kubelet-kubepods.slice` on kind. Fixed and not found, because a job with the host's view of the cgroup tree can make a second one. |
| `agent.nodeSelector`, `agent.affinity` | `{}` | Where the agent runs, on Linux nodes alone. A node without it gets no answer. |
| `agent.tolerations` | every taint | As above. |
| `agent.priorityClassName` | `system-node-critical` | What keeps the agent alive on a node whose pods have filled the memory they share: see [Why the agent is node-critical](#why-the-agent-is-node-critical). No other class does that, and `""` leaves the agent as it was in `v2.1.0`. |
| `agent.resources` | 50m and 64Mi, limit 128Mi | |
| `kernelLog.enabled` | `false` | Adds a container to each agent's pod that reads the kernel's out-of-memory lines by `syslog(2)`, as the node's uid 0 in the agent's group with `CAP_SYSLOG` alone, no token and no `hostPath`. The agent keeps what it hands over in its report, and the controller writes a line's limit as a `Log` reason where the counters name none, and `SliceLimit` or `NodeLimit` where the counters read `AbovePodsLimit` and the line places the kill; the gateway acts on no `Log` reason. Taken over, it reads the node's whole kernel log. |
| `kernelLog.resources` | 10m and 32Mi, limit 64Mi | |
| `controller.placement` | `NodeLabel` | `NodeLabel` requires `controller.nodeLabel`. `Taints` requires nothing, and refuses `controller.tolerations`. |
| `controller.nodeLabel.{key,value}` | `node-restriction.kubernetes.io/oom-reporter`, `controller` | The label. Its key has to be in the `node-restriction.kubernetes.io` namespace. |
| `controller.nodeSelector` | `{}` | Beside Linux. |
| `controller.tolerations` | `[]` | |
| `controller.priorityClassName` | `""` | |
| `controller.resources` | 20m and 64Mi, limit 256Mi | |
| `systemCriticalPriorityQuota.enabled` | `true` | A `ResourceQuota` in the release's namespace that permits pods of the `system-node-critical` and `system-cluster-critical` classes there, which GKE refuses without one. It counts those pods alone, does nothing on a cluster that does not refuse them, and is rendered only while `agent.priorityClassName` or `controller.priorityClassName` is one of the two. Set `false` where you make that quota yourself. |
| `systemCriticalPriorityQuota.maxPods` | `100000` | The quota's ceiling on those pods. Keep it above the number of nodes, since each has an agent. |
| `networkPolicy.enabled` | `true` | No ingress to either, and egress to the API server's ports alone. Needs a CNI that enforces NetworkPolicy. |
| `networkPolicy.apiServerCIDRs` | `[]` | Narrows that egress to these addresses. |
| `networkPolicy.apiServerPorts` | `[443, 6443]` | The API server's ports, before and after its Service's address is rewritten. |
