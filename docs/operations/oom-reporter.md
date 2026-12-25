# Which memory limit killed a container

> **Audience:** Platform engineer, Tenant operator

A container killed for memory reads `OOMKilled`, whichever limit ran out: its own, its pod's, or the one all of a node's pods share.
A kill for the node's own memory is expected to read the same, though none has been reproduced.
The oom-reporter says which one, as a condition on the pod and an Event beside it.
It is a chart of its own, `oom-reporter`, and needs nothing of the gateway's; [its own page](../oom-reporter.md) introduces it to someone who does not run the gateway.

It names the limit, and not whose memory filled it.
A job and its neighbours can each fill the limit the node's pods share, so `PodsLimit` on a runner says where to look, and not that the job is to blame.
Which of them dies is the kernel's pick, process by process: on a GKE node, a pod over its request that held its memory in one process was killed itself when it filled that limit, and the same pod with the same memory in twelve processes killed a runner under its request instead, three times each ([Q1475's run](../plan/q1475-node-fill-split.md#the-run)).

## What a pod gets

A condition of type `oom.actions-gateway.com/<container>`, and an Event whose reason is `OOM<reason>`, with the same words:

| Reason | What ran out |
|---|---|
| `ContainerLimit` | The container's own memory limit, or those of the pod's containers together |
| `PodLimit` | The pod's own limit (`spec.resources`) |
| `PodsLimit` | The limit all of the node's pods share, or, where the kubelet's alpha `QOSReserved` feature gate sets one, that of the pods of the pod's QoS class |
| `SliceLimit` | The limit of a cgroup above the node's pods, such as a systemd slice |
| `NodeLimit` | The node's memory as a whole |
| `AbovePodsLimit` | Memory above the node's pods that could not be placed: a slice's limit or the node's memory, or that of some of the node's memory nodes, which a cpuset or a memory policy names |
| `Unknown` | Not known from the counters. The condition's status is `Unknown` |
| `NoAgent` | Not known: no agent runs on the pod's node, so nothing measured the kill. The condition's status is `Unknown`, and an agent that starts later can replace it with what it reads |

A QoS class's limit is one the kubelet sets only with its alpha `QOSReserved` feature gate on and `qosReserved` memory configured, both off by default; without them both class cgroups have no memory limit, so on a default node every `PodsLimit` is the limit all pods share ([measured on kind](../plan/q1403-oom-kill-reporter.md#the-rule)).

With [the kernel log](#the-kernel-log-as-an-option) on, the same limits can also read `LogContainerLimit`, `LogPodLimit`, `LogPodsLimit`, `LogSliceLimit`, `LogNodeLimit` and `LogAbovePodsLimit`.

Only the kernel log places memory above the pods.
The counters see only that it ran out above them, and read `AbovePodsLimit`; the kernel's line for the same kill names the cgroup whose limit ran out, `SliceLimit`, or no cgroup where the node's memory ran out, `NodeLimit`.
Without the kernel log, both read `AbovePodsLimit`.
A slice's limit has been killed at on kind; a kill of the node's memory has not been reproduced anywhere, so `NodeLimit` rests on the kernel's source rather than on a kill seen.
A node-wide line reads `NodeLimit` only where the reader also has the kernel's header for that kill, which the log's buffer drops first; without it the kill reads `AbovePodsLimit`.
A kill made by hand with SysRq `f` (`echo f > /proc/sysrq-trigger`), which kills with memory to spare, prints the same line, and its header says so, so the reader refuses it and logs why.

A kill that ended no container, such as a build's child process, gets the Event `OOMProcessKilled` alone.

Read the condition of a pod's `runner` container:

```bash
kubectl get pod <pod> -n <namespace> \
  -o jsonpath='{.status.conditions[?(@.type=="oom.actions-gateway.com/runner")]}'
```

Read the Events:

```bash
kubectl get events -n <namespace> --field-selector involvedObject.name=<pod>
```

A pod that is deleted takes its condition with it, and an Event expires after an hour by default.

## What the gateway does with it

A failed job's `PlatformFaultOnFailedJob` Event and its record repeat a worker's reason, whatever the gateway is set to.
Whether the AGC also retries a kill by the limit the reason names is `ActionsGateway.spec.oomRetryPolicy`, and its default, `Auto`, turns that on wherever this chart guards the tenant's namespace and leaves it off everywhere else.
The chart's guard is an admission policy that lets no one but its controller write the condition, in the namespaces the chart writes to, so a reason the AGC acts on is one the reporter wrote.
Installing, upgrading or removing the chart re-resolves `Auto`, and the gateway's `status.oomRetryPolicy` says what it resolved to:

```bash
kubectl get actionsgateway <name> -n <namespace> -o jsonpath='{.status.oomRetryPolicy}'
```

A change in the value in effect restarts the AGC.

`UseReportedLimit` is that behavior set by hand, and `AssumeContainerLimit` turns it off whatever is installed.

Under `UseReportedLimit`, a runner killed for memory waits up to 30 seconds after its pod ends for the runner's condition to name a limit, and then:

| Reason | What the AGC does |
|---|---|
| `ContainerLimit` | What it does with no reporter: [raises the limit and re-runs](worker-rightsizing.md#when-a-job-runs-out-of-memory), or withholds; its Events now say the container's limit ran out |
| `PodLimit` | Raises nothing and re-runs nothing. A Normal `EvictionRerunWithheld` Event says the pod's limit ran out, and to raise it in the RunnerTemplate |
| `PodsLimit`, `SliceLimit`, `NodeLimit`, `AbovePodsLimit` | Raises nothing and re-runs nothing, and the kill does not count toward the retry pause. The Event says memory ran out above the pod; re-run the job by hand |
| `Unknown`, or no limit named in 30 seconds | What it does with no reporter, once the 30 seconds are up |
| `NoAgent` | What it does with no reporter, at once rather than after the 30 seconds |

The two withholds count in `actions_gateway_eviction_rerun_withheld_total{cause="oom", reason="above_container"}`.

Each kill's wait counts once in `actions_gateway_oom_reason_waits_total`, by how it ended: `limit`, `no_agent`, `no_limit`, `expired` or `pod_gone`.
`no_limit` is a condition that came and named no limit, `Unknown` or a reason from the kernel's log alone, and `expired` is no condition at all within the 30 seconds.
Both are handled as with no reporter, and the AGC logs a line with the pod's name: `the reporter's condition named no limit` or `no reporter's condition came ... in time`.
The share of `expired` alone says how often the reporter answers too late to act on:

```promql
sum by (namespace, runner_group) (increase(actions_gateway_oom_reason_waits_total{outcome="expired"}[1d]))
  / sum by (namespace, runner_group) (increase(actions_gateway_oom_reason_waits_total[1d]))
```

A rising share points at a loaded API server or reporter controller, since the 30 seconds is a guess at several times the reporter's delay.
A rising `no_limit` share instead says the reporter answers but cannot place the kill; read [what a pod gets](#what-a-pod-gets) for when it says `Unknown`.
`pod_gone` is a pod deleted while it waited, which no condition can be written on.

`Auto` resolves to `UseReportedLimit` only where this chart is installed with the tenant's namespace among those it is given.
There, an admission policy of the chart refuses anyone but its controller who adds, changes or removes one of its conditions.
Set `UseReportedLimit` by hand only where you trust who can write pod status in the tenant's namespace.
Without the guard, anyone who can write a pod's status can write the condition, and under `UseReportedLimit` a false `PodsLimit` withholds a re-run the job would have had; it cannot get a job a raise it would not have had.

## The agent on a node whose pods fill their memory

The kill this reporter is most needed for can take the reporter first.
When a node's pods fill the memory they share, the kernel kills the process with the highest score: its resident memory, plus its `oom_score_adj` thousandths of that limit.
The kubelet sets `oom_score_adj` from a container's memory request, 1000 less a thousand times the request over the node's memory, so the smallest requests score highest.
A pod of many small processes, as a parallel build is, can fill the node with no process of its own scoring above them.

**The chart from `v2.2.0` on** runs the agent's pod as `system-node-critical`.
The kubelet gives the containers of a pod of that class, by that name, −997, where every `Burstable` container is at 3 or above, so the fill kills every other pod's processes before the agent's, and the agent reads the kill.
No other PriorityClass does this: a class of your own changes which pods the scheduler preempts and the order the kubelet evicts in, and leaves the kernel's order as it was.
The [chart's README](https://github.com/actions-gateway/github-actions-gateway/blob/main/charts/oom-reporter/README.md#why-the-agent-is-node-critical) has each setting beside what it changes, and what to set where a cluster refuses the class.

**The chart of `v2.1.0`** runs the agent with a request of 64Mi, its log reader with 32Mi, and no class.
On a node reporting 15.6 GiB, as a 16 GB machine does, those are 996 and 998, above any job that requested more, so a fill of small processes kills both before it kills the job.
The agent restarts, and a kill made while it was down is one the counters cannot place:

| `kernelLog.enabled` | What the job's kill reads |
|---|---|
| On | `LogPodsLimit`, from the kernel's line |
| Off | `Unknown`, or nothing |

Under `oomRetryPolicy: UseReportedLimit`, none of those ends the AGC's 30-second wait.
The AGC then does what it does with no reporter: it raises the runner's memory limit and re-runs the job, for a kill that the runner's limit had nothing to do with, which is the action `UseReportedLimit` withholds wherever the reporter answers `PodsLimit`.
On kind, on 2026-12-13, a fill of 4 MiB processes from a pod requesting 256Mi restarted both containers and its own kill read `LogPodsLimit`; with the class set, neither restarted and it read `PodsLimit`.
On GKE the same day, three fills of twelve processes each killed both before the job's runner, whose kill read `LogPodsLimit`, and the AGC raised its limit and scheduled a re-run each time ([Q1475's run](../plan/q1475-node-fill-split.md#what-else-died-and-what-the-reporter-lost)); in one of them the kubelet also evicted the agent's pod for the node's memory, which the class prevents too.
On GKE, on 2026-12-25, the agent started and sampled at the class; no fill has been run against it there.

Whether the agent's containers have been killed on a node:

```bash
kubectl get pods -n <release-namespace> -l app.kubernetes.io/component=agent \
  -o custom-columns='NODE:.spec.nodeName,RESTARTS:.status.containerStatuses[*].restartCount,LAST:.status.containerStatuses[*].lastState.terminated.reason'
```

**To get the class on `v2.1.0` without upgrading**, set `agent.priorityClassName=system-node-critical`, which that chart already takes.
GKE refuses the class in a namespace with no quota scoped to it, and that chart makes none, so create it first:

```bash
kubectl apply -f - <<'YAML'
apiVersion: v1
kind: ResourceQuota
metadata:
  name: critical-pods-by-hand
  namespace: oom-reporter
spec:
  hard:
    pods: "100000"
  scopeSelector:
    matchExpressions:
      - operator: In
        scopeName: PriorityClass
        values: [system-node-critical, system-cluster-critical]
YAML
```

Its name is not the one a later chart gives its own quota, so an upgrade needs nothing done first; delete this one after it.

## Installing it

The [chart's README](https://github.com/actions-gateway/github-actions-gateway/blob/main/charts/oom-reporter/README.md) has the install command, the values, and what an install that fails partway leaves.
It runs an agent on every node, which reads the node's cgroup counters through a read-only `hostPath`, and one controller, which writes the conditions and Events.
Three admission policies hold each to less than its grants, a fourth refuses anyone else a write of the controller's conditions, and no value turns them off.

It is off unless installed.
It adds a `hostPath` pod on every node, a namespace at the Pod Security level `privileged`, and write access to the status of pods in the namespaces it is given.
That pod is `system-node-critical`, and the chart makes a `ResourceQuota` in its namespace that permits the class where a cluster refuses it without one.

During an upgrade that adds a level for the kernel log's lines, an older controller still running skips each line of the new level and logs `skipped lines of a level this controller does not know`; the report's kills and other lines still count.

## The kernel log, as an option

`kernelLog.enabled`, off by default, adds a second container to each agent's pod.
It reads the kernel's own line for each out-of-memory kill, which names the limit outright, and hands the agent four numbers for it: the pod, the container killed, where the limit was, and when.
The agent keeps them in its report ConfigMap.
The controller reads each line beside the counters, for a container its status shows `OOMKilled` with exit code 137:

| Counters | Kernel's line | Reason written |
|---|---|---|
| A limit | The same, or none | The counters' |
| `AbovePodsLimit` | A slice's limit, or the node's memory | `SliceLimit` or `NodeLimit`: both say memory ran out above the pods, and the line says where |
| A limit | Another | The counters', and the condition and Event add what the line names |
| `Unknown`, or the agent missed the kill | A limit | `Log` and the line's limit, such as `LogContainerLimit`, with status `True` and an Event of the same name |
| `Unknown`, or the agent missed the kill | None | As with the option off |

A `Log` reason replaces nothing but `Unknown`, and the counters' later answer replaces it.
The line can reach the controller in a later report than the counters' answer, so a condition can read `AbovePodsLimit` for a few seconds before it reads `SliceLimit` or `NodeLimit`.
The gateway acts on none of them: under `oomRetryPolicy: UseReportedLimit` they end no wait and change no action, and the failed job's record says the kernel's log alone named the limit.

Turning it on grants more than the counters need:

| | The log reader's container |
|---|---|
| Runs as | The node's uid 0 in the agent's group, with every capability dropped but `SYSLOG`, no privilege escalation, and a read-only root filesystem |
| Has | No service-account token, no `hostPath`, no device. The chart moves the agent's token into the agent's container alone |
| Reaches, taken over | The node's whole kernel log, which names every process in each kill's dump and its size, any tenant's; it can clear that log, and take lines from a reader of `/proc/kmsg` |
| Is refused by | A policy that refuses added capabilities, a security module that refuses `syslog(2)`, and `hostUsers: false` |

Where a security module or `hostUsers: false` refuses the read, the container logs `cannot read the kernel's log` once and stays running with nothing to read, so the pod stays ready and the option reports nothing.
GKE's Container-Optimized OS (kernel 6.12.105+) does not refuse it: on dogfood, every node's reader read each kill's line, and a kill made while its node had no agent read `LogContainerLimit` 2 seconds after the agent came back.

A container's process can make the kernel print a cgroup name of its choosing in that line, so the reader takes a line only in the form the kernel prints and refuses the rest, logging each refusal by its reason.
Read them:

```bash
kubectl logs -n <release-namespace> <agent-pod> -c log-reader
```

On the repository's kind lane the option is on, each kill's line is required in the agent's report at the limit the kernel names, and a line a job forged with its own cgroup names is required to be refused.
A kill made while the worker had no agent is required to read `LogContainerLimit`.
A fill of the pods' limit by many small processes is required to leave both of the agent's containers running, and to read `PodsLimit`.
A line a job forges about its own pod can still be taken, and then reads as a `Log` reason on that pod alone, which the gateway does not act on.

## Where its answers have been checked

Each answer comes from a rule over the cgroup counters, and the rule's tests hold it to the limit the kernel's own line names for the same kill.

| Where | Kernel | Limits met |
|---|---|---|
| A local container | 6.12.76 | A container's, a pod's, the pods' |
| kind, two workers | 6.12.76 | A container's, a pod's, the pods', above the pods |
| GKE, four filled nodes and one runner at its own limit | 6.8.0-1064-gke | The pods', a container's |
| GKE with the reporter installed, Container-Optimized OS | 6.12.105+ | A container's, the pods' |

On GKE, a kill at the pods' limit also took processes of other pods than the job's: the node's metrics collector, in every run.
Those containers kill one process and not their whole group, so the counters cannot tell such a kill from a neighbour's: of the collector's eight kills, as a watch of the files read them, six were answered `Unknown`, one `PodsLimit`, and one not at all.
The job's runner was answered with the right limit in all five runs.

In the first GKE row the agent did not run: the counters were recorded there, and the rule replayed them.
In the second, the chart ran with the kernel log on, beside a gateway.
Four runners killed at their own limit read `ContainerLimit`, and one killed when a neighbour filled the pods' limit read `PodsLimit`, each within 6 seconds of the container's end, and each kill's kernel line named the same limit.
The kernel placed the own-limit kills at the pod's cgroup: on a pod with one container and no pod-level limit, the kubelet caps the pod at the container's limit, and that cap is reached first.

What GKE has not shown is a node filling up (`NodeLimit`) or a pod-level limit.
On kind, the repository's CI installs this chart and kills a container at each of the four limits, on every merge that changes the reporter, and requires the right condition and Event for each.
The replay assumes every container's `cgroup.stat` shows nothing below it, and takes `memory.oom.group` from whether a container's counters show a group kill, since the recording did not read it.

## What it does not cover

| Workload | What it says |
|---|---|
| A `privileged-dind` job's own containers | Nothing when one of those is killed at its own limit, since it is outside every pod. When they fill the node, the runner's kill reads `AbovePodsLimit`, `SliceLimit` or `NodeLimit` with the kernel log on, or `PodsLimit` under a `--cgroup-parent` |
| Kata | Nothing for a kill inside the guest. The virtual machine killed by the host reads as any other pod's kill |
| A cgroup v1 node | Unsupported |
| GKE Autopilot | Expected not to admit the agent's `hostPath` |
