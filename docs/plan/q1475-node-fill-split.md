# Q1475: one process or many, filling a node

> **Status: Complete.** Run on 2026-12-13 from 20:10 to about 21:05 UTC, three times in each arm, on one node; [the run](#the-run) is below.
> Both arms killed in the order predicted; the plan's prediction that neither arm would take the node `NotReady` or evict a pod failed, in four runs and one.
> The plan was reviewed before the run, and the holds that review raised are answered in it; the sections before [the run](#the-run) are the plan as it stood then, but for the status.
> A re-run of the twelve-process arm on the 2.2.1 chart, on 2026-12-29, stopped before its first fill, because dogfood's scale set ran no job; [its readings](#2026-12-29-re-run-on-the-221-chart-stopped-before-a-fill) are after the run's.

## What it decides

When a pod over its request fills the limit a node's pods share, the kernel kills the process with the highest score: its resident memory plus `oom_score_adj` thousandths of that limit (`oom_kill.c`, v6.12, read for [Q1316](q1316-dogfood-reproduction.md#kill-order-computed)).
The kubelet sets a Burstable container's `oom_score_adj` from its memory request alone, and its own comment says the heuristic "won't work if a container has many small processes" (`pkg/kubelet/qos/policy.go`, v1.35.5, read 2026-12-13 for Q1475).
So which pod dies depends on how the over-user's memory is split among its processes, and this repository has read one split: Q1316's seven fillers of 4 GiB each, which stopped at the first worker's kill.

This run fills one node twice over with the same pod, once as one process and once as many, and reads every kill in order.
It decides whether the kubelet's comment holds on a real node in both directions, and so what [the operator's page](../operations/oom-reporter.md) can say about who dies when a neighbour fills a node, where today it says only that `PodsLimit` on a runner "says where to look, and not that the job is to blame".

## The venue, and why it is not the row's

The row names the dogfood e2e pool under Q1316's shape.
That venue no longer answers its question: since #2582 the oom-reporter is installed and kept, and its values (`deploy/dogfood-oom-reporter/values.yaml`, read) cover the namespace `gag-dogfood` alone and keep the agents off the `e2e` pool, because the release gate measures that pool.
A runner killed there has no agent on its node and sits in a namespace the chart does not write to, so the reporter's half of every reading would be missing.

**The venue is the standing tenant**: namespace `gag-dogfood`, RunnerSet `ci`, runner label `gag-ci-scaleset`, on the `workers` pool.
It is where the installed reporter's agents run and the one namespace it writes to, and it is where [Q1436](q1403-oom-kill-reporter.md#what-to-measure-first) read a kill at the pods' limit on 2026-12-07.
It needs no change to the reporter's values, the node pools or the gateway.
Push and pull-request CI never route to dogfood: only a `workflow_dispatch` with `target_gag=true` does (`scripts/dogfood/start.sh`, read), so with `GAG_ROUTE_VARS=0` the only jobs on `gag-ci-scaleset` are this run's.

What that changes from Q1316's shape, which is the shape of the post's opening case, and which the record says beside every figure:

| | Q1316, R3 | This run |
|---|---|---|
| Node | `n2-standard-8`, 32 GiB, `kubepods` 27.8 GiB; Ubuntu, kernel 6.8 (read) | `e2-standard-4` Spot, 16 GiB (`setup.sh`, read); `kubepods` and the kernel read at R0. Q1436's nodes were Container-Optimized OS on 6.12.105+ (read) |
| Workers on the node | Two, each a runner and a Docker sidecar | One: the set's CPU request is clamped to 3 (`maxRequests.cpu`), on a node with about 3.9 CPU allocatable (computed), so a second does not fit |
| Runner's memory | 1Gi request, 3Gi limit | 5696Mi request, 7936Mi limit, from the set's `Throughput` sizing (`status.sizingRecommendation`, read 2026-12-13; it moves with samples, so R0 reads the pod) |
| What the runner holds | Its own processes, about 130 MB (read) | A step holding 2 GiB in one process, below its request (below) |
| Filler's request | 12Gi | `F`, set at R0 so the pod fits beside the runner and its `oom_score_adj` is below the runner's (below) |

**Rejected: widening the reporter to the e2e pool for the run.** It would keep Q1316's node shape, at the cost of a `helm upgrade` of the kept install twice and the e2e namespace's AGC restarting on each, on the pool the release gate measures.
It would read the same scoring on a different node size, which the kernel's formula takes as a parameter.

## The arms

Both arms put the same filler pod on the same kind of node beside the same worker job, fill to the same total at the same aggregate rate, and hold for the same time.
**The one difference is how the filler's total is split among its processes.**

| | Arm 1, one | Arm 2, many |
|---|---|---|
| Processes | One, holding all of `T` | `k` of unequal size summing to `T`, each below `θ − 0.5 GiB` |
| Everything else | Identical | Identical |

The pod, `q1475-fill`, is created in `gag-dogfood`:

- `nodeSelector` on the worker's node by hostname, the `dedicated=workers:NoSchedule` toleration, `restartPolicy: Never`, `activeDeadlineSeconds: 600`.
- Memory request `F`, CPU request 100m, no limit.
- Pod Security `baseline`, which the namespace enforces (read): non-root, every capability dropped, no `hostPath`, read-only root filesystem.
- Image `python@sha256:9ef1a599f863231c3d91e941389bfdc4a2d6070557243d54df1a4e57015b960e` (3.13-alpine, Q1316's), with the script as the container's arguments.
  No ConfigMap: the GMC's `gmc-tenant-resource-guard` policy covers ConfigMaps in tenant namespaces and not pods (read 2026-12-13).

Its script, the same in both arms but for one argument, the list of process sizes:

1. Prints its own `oom_score_adj`, its container's `memory.oom.group`, and the node's `MemTotal`.
2. Forks one child per size; each writes its size in 16 MiB steps, all children at a rate proportional to their size, so every arm reaches `T` together at an aggregate 200 MiB/s.
   The total takes about `T / 200` seconds.
   Every byte is written, so each step is resident (measured locally: a 32 MiB child read 38,300 kB `VmRSS`, its interpreter included).
3. Every 0.5 s, the parent prints each child's pid, `VmRSS` and `oom_score_adj`, and each child's exit status as it happens.
4. Holds `T` for 120 s, then the children exit and the pod ends `Succeeded`.

Unlike Q1316's filler, **it does not stop at a kill of anything else**: the fill goes on to `T` whoever dies on the node.
**A kill of any of its own processes ends the whole container**, because worker nodes here run containers with `memory.oom.group` at 1 ([04-operational-flows.md](../design/04-operational-flows.md#out-of-memory-under-right-sizing-the-first-retry-class-scale-set-q1183), measured on dogfood under the kubelet the run uses).
The kernel still picks its victim by each process's score, so the split decides whether the filler is picked; once it is, the filler is one kill, however many processes it had, and its last 0.5 s line is what its log keeps.
Locally, under Docker with no group, a 160 MiB child was killed and its two siblings ran to their end; that is the behaviour the run does not expect.

The worker job, `q1475-probe.yml` on a throwaway branch `claude/q1475-probe-run`, push-only with `[q1475-probe]` in the message and `permissions: {}`, runs one job on `gag-ci-scaleset` that:

- does nothing on a run attempt above 1, so an AGC re-run repeats no reading;
- prints its container's `memory.max` and `memory.oom.group`;
- prints, every second, each of its container's processes' pid, `comm`, `oom_score_adj` and `VmRSS`;
- after 30 s, holds 2 GiB in one process (`{ head -c 2048M /dev/zero; sleep 900; } | tail > /dev/null`, Q1436's hold), for 15 minutes.

Its log streams to GitHub, so what it printed before a kill survives the kill, up to the stream's last flush.
`gh` serves a job's log only once the job ends, so the log confirms the runner's scores after a run and does not supply them before it.

## Order and number of runs

Arm 1, arm 2, arm 1, arm 2, each on a fresh worker job, so each arm runs twice and the two alternate.
A fifth and sixth (arm 1, arm 2) run only where the first four end inside 2 hours of step 1.
The record says how many times each arm ran, and on which node, by name and boot ID.

**A node is reused only once it has recovered.** The `workers` pool keeps an idle node for some minutes, so a run can land on the node the run before it filled, and arm 2 is expected to leave that node's DaemonSet containers, the reporter's among them, in crash backoff, which the kubelet resets only after 10 minutes running.
So R0's gate below requires every container on the node `Ready` with no restart in the last 10 minutes; where it fails, the run waits for it, or for a new node.

## R0: the node's own scores, before each fill

Read once a worker is `Running` and its step has held 2 GiB for 30 s, and before the filler starts:

- **The runner's**: `adj_r` computed from the runner container's memory request on the pod, and `rss_r` taken as the 2 GiB the holding `tail` writes; the runner container's working set from the kubelet's summary checks that it holds them.
  The job's log, read after the run, gives the measured figures, and a difference of more than 2 in `adj_r` or 0.25 GiB in `rss_r` voids the run.
- **The filler's**: `adj_f` is computed from `F` by the kubelet's formula, and read from the pod's first line when it starts; a difference of more than 2 voids the run.
- **`L`, `kubepods`' limit**: node `capacity` less the kubelet's `kubeReserved` and `systemReserved` memory, from `kubectl get node` and the kubelet's `configz` (read-only, through the API server's node proxy).
  That is computed; the kernel's line for the first kill names `oom_memcg=/kubepods`, which says the limit was this one and not its value.
- **The node's other pods**: every pod on the node with its QoS class, requests and priority class, the `oom_score_adj` each container is computed to get, and the ones computed above the runner, as Q1316's R0 did.
- **`U`**: the pods' memory on the node, from the kubelet's summary (`/api/v1/nodes/<node>/proxy/stats/summary`, read-only), the runner's own `R_r` among it.

From those, before the filler starts, the record writes down:

- `θ = rss_r + (adj_r − adj_f) × L / 1000`, the resident memory at which one filler process outscores the runner's largest.
- `F`: the largest whole GiB with `F > ` the runner's request and the pod still schedulable; on these figures about 6 GiB (computed from GKE's documented reservations, not read).
- `T = L − U + R_r / 2`: the fill passes `kubepods`' limit by about half the runner's memory while the runner lives, and leaves about half of it free once the runner is gone.
- Arm 2's sizes: the fewest `k` whose sizes in the ratio 1 : 2 : … : `k` sum to `T` with the largest below `θ − 0.5 GiB`.

On the planning figures (`L` about 13 GiB, runner at 643 holding 2.3 GiB in its container and 2.1 in its largest process, the node's DaemonSets at 0.8 GiB, filler at 6 GiB and 615; computed, not read), `θ` is about 2.5 GiB and `T` about 11 GiB, so arm 2 is about eleven processes, from 0.2 to 1.8 GiB.
A process that small is a compiler's or a test binary's, which is the case the kubelet's comment names.

**R0 is a gate.** The fill does not start, and the run is recomputed, where: `adj_f` is not below `adj_r`; `θ − 0.5 GiB` is below 0.5 GiB, so arm 2 would need tiny processes; another worker is on the node; or a container on the node is not `Ready`, or restarted in the last 10 minutes.

The scores the gate and the predictions use are the kernel's: resident memory of every kind, anonymous, file and shared, which the kernel's `Killed process` line prints separately and the record sums.
A forked child's resident memory includes the interpreter pages it shares with its parent, a few MiB each (computed from the local reading above), which is small beside the 0.5 GiB margin.

## Predicted

Written before the run, from the formula and the R0 figures above; the record keeps these lines as they are.

**Arm 1.** The filler's one process passes every other score by several GiB once it holds about 40% of `L` (computed: it then outscores a container at 994), which is long before the limit.
So the **first kill is the filler**, its whole container, `OOMKilled` 137, the pod `Failed`, and **nothing else dies**: the runner's job runs on to its end, and no DaemonSet container restarts.
The reporter is untouched by the fill, so the filler's pod gets `oom.actions-gateway.com/fill` with `PodsLimit` and an `OOMPodsLimit` Event within seconds.
The AGC does nothing: no worker died.

**Arm 2.** No filler process reaches `θ`, so the kernel goes down the scores: **first every container R0 lists above the runner**, each `OOMKilled` and restarted by its kubelet, then **the runner's container**, `OOMKilled` 137, pod `Failed`; **the filler's container is never killed**, and the filler holds `T` to its end.
Each of those is counted as one kill of one container, however many processes the group took with it.
The containers expected above the runner are the small-request DaemonSet ones that are not node-critical: from Q1316, the metrics collector and its config reloader (read there at 999), and **the oom-reporter's own agent and kernel-log containers**, which request 64Mi and 32Mi with no priority class (`charts/oom-reporter/values.yaml`, read) and so compute at about 996 and 998.
So the reporter is expected to be killed by the fill before the runner is, and to be restarting when the runner dies.
Its reading of the runner is therefore **not predicted**; the two outcomes and what the AGC does with each are written down instead:

- A counter reason, `PodsLimit`, on the runner within 30 s of its end: the AGC withholds as `above_container` and raises `EvictionRerunWithheld`, as Q1436 read.
- No counter reason by then: the AGC acts as it would with no reporter (`oom_reason_wait.go`, read), raising the runner's limit and asking GitHub to re-run the job, and the reporter's later answer, if any, is a `Log` reason from the kernel log, as Q1436's kill with no agent read `LogContainerLimit` 25 s after it.
  The re-run is a second worker that can land on the filled node while the filler holds; its job does nothing, and its node and start are recorded against the fill's window.

Arm 2 also makes several kills a few seconds apart, and the kernel rate-limits the report that carries its `oom-kill:` line (the reviewer's reading of `oom_kill.c` v6.12, not checked here), so the runner's kill may have no such line where arm 1's single kill will; the `Killed process` line is not limited.
The record says, per kill, whether each line was there.

Neither arm is predicted to evict a pod, to raise the kubelet's `SystemOOM` Event, or to take the node `NotReady`: the fill stops at `kubepods`' limit, about 2.6 GiB under the node's memory (computed), as Q1316's four did with every node staying ready.

**A result that contradicts either is as useful as one that confirms it.** What the record cannot use is a pair of runs whose arms differed in more than the split, so anything that differed is written beside the result.

## What each kill records

For every kill, in order, side by side, each figure marked read, measured or computed:

| Source | How it is read |
|---|---|
| The pod's container status: `reason`, `exitCode`, `finishedAt`, `restartCount` | `kubectl get pod -w -o json`, started first, every line stamped on arrival |
| The Node's Events: `SystemOOM`, node-problem-detector's `OOMKilling` | `kubectl get events --field-selector involvedObject.kind=Node,involvedObject.name=<node> -w`, stamped |
| `container_oom_events_total` for the victim | The kubelet's cAdvisor metrics through the node proxy, scraped every 5 s through the fill's window, since a killed container's series goes with its cgroup and a restarted one starts again at 0 |
| The kernel's `oom-kill:` line, and the `Killed process … anon-rss … file-rss … shmem-rss … oom_score_adj` line | The reporter's report as the agent logs it, and node-problem-detector's `OOMKilling` message, which carries the second line; each marked present or absent |
| What the filler's container was charged at its peak, beside `T` | `container_memory_max_usage_bytes` or the working set from the same scrape, so the arms' interpreter overhead is read and not assumed |
| The reporter's condition and `OOM<reason>` Event, and the delay from the container's `finishedAt` | `kubectl get pod -o json` and the namespace's Events, stamped |
| What the AGC did | Its log's `scale-set job failed` lines, `PlatformFaultOnFailedJob` and `EvictionRerunWithheld` Events, and whether a run attempt 2 appeared |
| Scores at the kill | The victim's `oom_score_adj` and its three resident counts summed, from the kernel's line; every survivor's from the last filler and job samples before the kill |

And for each run: whether the filler was ever among the killed, the filler's summary line, and the order of every kill on the node in the fill's window.

## The standing install, first seen

Nothing of the kept install has been seen with nodes up (#2582's session; read again 2026-12-13: no nodes, the release `deployed`, `status.oomRetryPolicy` `AssumeContainerLimit`, since the GMC has not run since the install).
The run records, once the system pool is up and before the first fill: whether the controller and each agent are `Running`, on which pool; what `status.oomRetryPolicy` resolves to, and whether the AGC restarted to take it; and anything left `Pending` on the system pool, with its reason.
`UseReportedLimit` not resolving is not an abort, and is written down, since arm 2's AGC reading then reads `AssumeContainerLimit`'s behaviour instead.

## The run

Times are UTC on 2026-12-13.
"Kernel" means the kernel's `Killed process` line, read from node-problem-detector's `OOMKilling` Event on the Node, which carries it verbatim; the `oom-kill:` line itself was not read directly, since the reporter's agent does not log it, but the reporter's `Log*` reasons are built from nothing else (`cmd/oomreporter/internal/kernlog/kernlog.go`, which requires `constraint=CONSTRAINT_MEMCG` with an `oom_memcg=` path), so every `LogPodsLimit` below shows that line was present and named the pods' limit.

**Arm 1, one process: the filler died and nothing else did, in 3 of 3.** **Arm 2, twelve processes: every container R0 listed above the runner died, then the runner, and the filler never did, in 3 of 3.** Both kill orders are what the plan predicted.
Its other prediction failed: the node went `NotReady` for 10 to 21 s in four of six runs, and run 6 evicted a pod, where the plan said neither arm would do either.

### The standing install, as it was seen

The system pool came up from 0 at 20:10 on kubelet `v1.36.6-gke.1146000` (read), newer than the `v1.35.8` this plan and #2582's README assumed.
By 20:13:54 `status.oomRetryPolicy` read `UseReportedLimit`, the AGC Deployment carried `AGC_OOM_RETRY_POLICY=UseReportedLimit`, and the AGC pod was 48 s old on a ReplicaSet first created 2026-12-07 20:43, which is a restart to take it.
The reporter's controller and both system-pool agents were `Running` with no restart; nothing on the cluster was `Pending`.
Each `workers` node that came up got an agent within seconds.

### The node

Every run was on one node, `gke-gag-dogfood-workers-25afbc61-v6sm`, boot ID `97c402ee-0fee-40c5-ae78-ae4f2f29a2ab` throughout: e2-standard-4 Spot, Container-Optimized OS, kernel `6.12.114+` (read).

| Figure | Value | How |
|---|---|---|
| Node memory capacity | 16773111808 bytes, 15.621 GiB | Read |
| `kubeReserved` memory, `systemReserved` | 2150Mi, none | Read, kubelet `configz` |
| `kubepods`' limit `L` | 14518673408 bytes, 13.522 GiB | Computed: capacity less the reservations |
| `memory.oom.group` in the filler's and the runner's containers | 1 | Read from inside each |
| The runner's memory request and limit | 5696Mi and 8470Mi | Read on the pod; `memory.max` 8881438720 inside it. The limit is the `Throughput` profile's, the observed peak 5647Mi times `limitHeadroomPercent` 150 (computed), not the 7936Mi limit in the set's `status.sizingRecommendation`, which that profile does not apply |
| `oom_score_adj`, the runner's processes | 644 | Computed, then read in the job's samples and the kernel's lines |
| `oom_score_adj`, the filler (6Gi requested) | 616 | Computed, then read from the filler and the kernel's lines |
| `oom_score_adj` of the containers above the runner | Metrics collector and reloader 999, the reporter's log-reader 998 and agent 996 | Computed, then read in the kernel's lines; every other container on the node computes -997 (critical priority) |
| Pods' memory before each fill, the runner holding 2 GiB | 2929 to 3003 MiB, the runner's container 2177 to 2190 MiB | Read, kubelet summary |

From those, before run 1: `θ = 2.0 + 28 × 13.522 / 1000 = 2.379` GiB and `T = 13.522 − 2.912 + 1.066 = 11.68` GiB, so arm 2 took twelve processes of 160 to 1840 MiB (computed).
Those sizes, and a total of 11,952 MiB in both arms, were held for all six runs.
The job's own samples, read after runs 1 and 3, put the runner's largest process, the holding `tail`, at 2,113,176 and 2,107,700 kB, so `rss_r` was within 0.02 GiB of the 2.0 GiB the gate assumed.

### Each run

| Run | Arm | Filler applied | Kills, in order | Filler killed |
|---|---|---|---|---|
| 1 | One | 20:18:29 | The filler (20:19:31) | Yes |
| 2 | Many | 20:22:30 | Collector 20:23:29, reloader :31, log-reader :32, agent :33, the runner 20:23:34 | No; completed, 12 of 12 children exit 0 |
| 3 | One | 20:33:58 | The filler (20:34:57) | Yes |
| 4 | Many | 20:37:24 | Collector 20:38:24, reloader :25, log-reader :26, agent :28, the runner 20:38:29 | No; completed |
| 5 | One | 20:52:18 | The filler (20:53:18) | Yes |
| 6 | Many | 20:55:38 | Collector 20:56:38, reloader :39, log-reader :40, agent :41 (twice), two `runc` processes of the log-reader's restart :42 and :43, the runner about 20:56:45 | No; completed |

Each kill of a container took its whole group, which the kernel's lines show as the victim and then each of its siblings, and is counted once.
No run raised the kubelet's `SystemOOM` Event, and no pod but the reporter's agent in run 6 was evicted.
The runner was never killed in arm 1, and every arm 1 job was cancelled to end it.

### One kill per arm, side by side

| Source | Arm 1, run 1: the filler | Arm 2, run 2: the runner |
|---|---|---|
| Container status (read) | `OOMKilled`, 137, `finishedAt` 20:19:32 | `OOMKilled`, 137, `finishedAt` 20:23:35; pod `Failed` |
| Node Events (read) | `OOMKilling` 20:19:31 for the child and its parent; no `SystemOOM`; `NodeNotReady` 20:19:39 to `NodeReady` 20:19:49 | `OOMKilling` for each of the five containers above, and for the runner's `tail`, `wrapper`, `run.sh` and `run-helper.sh`; no `SystemOOM`; the node stayed `Ready` |
| Kernel's line for the victim (read) | `python3`, `anon-rss` 11151452 kB, `file-rss` 2124 kB, `oom_score_adj` 616 | `tail`, `anon-rss` 2106752 kB, `file-rss` 1348 kB, `oom_score_adj` 644 |
| `container_oom_events_total` (read) | 0 in every scrape; the series was gone by the first after the kill | Not read: the series went with the container, as for the filler |
| Reporter's condition and Event (read) | `PodsLimit`, `OOMPodsLimit` at 20:19:32, the second the container ended; condition at 20:19:35 | `LogPodsLimit` ("the kernel's log says, where the counters say nothing"), `OOMLogPodsLimit` at 20:23:35, condition at 20:23:39 |
| What the AGC did (read) | Nothing: no worker died | At 20:24:05, 30 s after the end, it scheduled a re-run and raised the job's limit from 8470Mi to 12736Mi; at 20:33:11 it logged the platform fault with `oomReason` `LogPodsLimit`; the re-run was then withheld as `superseded`, because run 3 had started on a newer commit |

Run 4's re-run was not superseded, since nothing was pushed until it concluded: the AGC released it at 20:50:22 and attempt 2 ran with a 12736Mi limit, its `MemoryLimitRaisedForRetry` Event saying the termination reason "does not say whether it reached that limit or memory ran out above it, as on a full node", beside a condition on the same pod that said the pods' limit.
Run 6's was parked at 20:57:15 and never ran, since run 6 was cancelled for the restore.

### The scores, as read

The kernel's score is resident memory plus `oom_score_adj` thousandths of `L`; with `L` computed as above:

| Run | Process | Resident, read | Score |
|---|---|---|---|
| 1 | The filler's one process, at its kill | 11,153,576 kB (10.64 GiB), kernel | 10.64 + 8.33 = 18.97 GiB |
| 1 | The runner's `tail`, the same second | 2,113,176 kB (2.02 GiB), the job's sample | 2.02 + 8.71 = 10.72 GiB |
| 1 | The reporter's agent | 31,624 kB (0.03 GiB), kernel in run 2 | 0.03 + 13.47 = 13.50 GiB |
| 2 | The runner's `tail`, at its kill | 2,108,100 kB (2.01 GiB), kernel | 2.01 + 8.71 = 10.72 GiB |
| 2 | The filler's largest process, 0.5 s before | 1,731,288 kB (1.65 GiB), the filler's sample | 1.65 + 8.33 = 9.98 GiB |

So in arm 1 the filler's one process outscored every other on the node, the agent's included, by 5.5 GiB, and in arm 2 the runner outscored the filler's largest by 0.74 GiB, as the plan's threshold said; runs 4 and 6 read the largest at 1,729,040 and 1,730,844 kB.
The kubelet's comment holds on this node in both directions: one pod over its request by 5.7 GiB was killed when its memory was one process and killed a runner under its request when the same memory was twelve.

### What else died, and what the reporter lost

In arm 2 the fill killed the reporter's agent and kernel-log reader before the runner in 3 of 3, as predicted.
Both are Burstable with requests of 64Mi and 32Mi, and the kubelet sets -997 only for Guaranteed or critical-priority pods, so they score near 1000 whatever their memory (read: 996 and 998).
With the agent down, the counters named nothing, and the runner got the kernel log's `LogPodsLimit` in all three; under `UseReportedLimit` that reason does not end the AGC's wait (`oomLimitReasons` in `oom_reason_wait.go`), so after 30 s the AGC raised the runner's limit and asked for a re-run, which is the action `UseReportedLimit` exists to withhold when the pods' limit ran out.
In run 6 it went further: the log-reader's restart failed when its own `runc` init was killed, and at 20:56:44 the kubelet evicted the agent's pod, "the node was low on resource: memory.
Threshold quantity: 100Mi, available: 132Ki"; the DaemonSet replaced it at 20:56:55.
The metrics collector was killed first in every arm 2 run, so the node's Managed Prometheus series have gaps at each.

The node went `NotReady` for 10 to 21 s in four of six runs: all three of arm 1's, and run 6's.
Each time the kubelet reported the network plugin unready, Cilium's agent failing its health check; the agent is node-critical and was never killed.
In runs 2 and 4 the same health check failed only as `NetworkNotReady` on pods whose containers were restarting, with the node `Ready` throughout.
Q1316's fills, on an n2-standard-8, kept every node `Ready`.
Nothing here says why this node did not: Cilium's agent runs inside `kubepods` too, and arm 1 took the node `NotReady` in 3 of 3 where arm 2 did in 1 of 3, so the cause is unmeasured.

### What is weak in it

- **One node, one kernel and one image for all six runs.** The arms alternated on it, so neither arm had a node the other did not, but nothing here says how another node shape picks.
- **`L` is computed, not read**, from the node's capacity and the kubelet's reservation; the scores above take it as given.
- **The kernel's `oom-kill:` line was read only through the reporter**: it was present for each arm 2 runner kill, which read `LogPodsLimit`, but whether the rate limit dropped the lines of the containers killed before it is unknown.
  The `Killed process` line was there for every kill but the runner's in run 6, which node-problem-detector folded into a combined Event.
- **cAdvisor gave nothing usable.** `container_oom_events_total` read 0 for the filler in every scrape, and every victim's series was gone at the next scrape.
  The filler's `container_memory_working_set_bytes` and `container_memory_max_usage_bytes` both stopped at 8.09 GB 14 s before its kill in run 1, the sample timestamp unchanged across three scrapes, while the process held 11.15 GB; so the filler's peak charge is not read from either, and `max_usage` read non-zero on this cgroup v2 node.
- **No killed runner's job log survived**: GitHub served "log not found" for run 2, so the runner's scores at an arm 2 kill rest on the kernel's line, and its survivors' on the arm 1 jobs' samples.
- **The many-process arm's re-run was confounded once**: run 2's was withheld as `superseded` by the next probe push, which is the probe's sequencing and not the reporter's; run 4's is the clean reading.
- **The runner held 2 GiB in one process**, so it stands for a job whose largest process is 2 GiB; a job with smaller processes has a lower threshold, `θ`, and loses to smaller fillers.

### What it settles

- Neither arm stays clear of the node: a fill to the pods' limit on this e2-standard-4 took the node `NotReady` for 10 to 21 s in four of six runs and, in one, had the kubelet evict a pod at 132Ki available, so a probe here cannot count on the node or its DaemonSets riding the fill out.
- The kubelet's own comment, that its scoring "won't work if a container has many small processes", is read on a real node: the same pod, the same request and the same total memory killed itself as one process and killed a runner as twelve, three times each.
- A runner reading `PodsLimit`, or `LogPodsLimit`, has been killed by a neighbour that was never touched, so the operator's page can say more than "where to look".
- On a node filled to the pods' limit, the reporter's own agent dies before the runner, and the AGC then acts on no reason; that is now a measured defect of the chart's default install, with a fix in its own session.

## 2026-12-29: re-run on the 2.2.1 chart, stopped before a fill

The fix shipped in v2.2.0 and is in v2.2.1: the chart runs the agent at `system-node-critical` by default (#2592).
This re-run was to repeat arm 2, twelve processes, three times on dogfood with that chart at its defaults, and read whether the agent outlives the fill.
**No fill ran, so whether the agent outlives one on GKE is still unmeasured.** What was read is the install, the agent's scores on a `workers` node, and why the run stopped.
Times are UTC on 2026-12-29.

### The install, before and after

Dogfood was not on 2.2.1.
`helm history` read revision 9, chart `oom-reporter-2.1.0`, from 2026-12-27, with `agent.priorityClassName: ""` in its computed values and no class on the DaemonSet.
`scripts/dogfood/lib/oom-reporter.sh` pins 2.1.0 and every release gate's `setup.sh` re-applies it, which is why 2.2.0-rc.1 (revision 3) lasted 74 s.
Karl decided on 2026-12-28 to upgrade and keep it, so the run installed 2.2.1 through `ops.sh oom-reporter-install` with the digest `docs/releases/v2.2.1.md` lists, and [#2772](https://github.com/actions-gateway/github-actions-gateway/pull/2772) moves the pin.

| Reading | Value | How |
|---|---|---|
| Release | Revision 10, `oom-reporter-2.2.1`, `deployed`, 01:02:25 | Read, `helm history` |
| Agent pods | `system-node-critical`, priority 2000001000, Burstable, 0 restarts | Read on both system-pool agents and the `workers` node's |
| The chart's quota | `oom-reporter-critical-pods`, `pods: 2/100k` | Read; it admits the class outside `kube-system`, which GKE requires |
| `status.oomRetryPolicy` | `UseReportedLimit` | Read |
| The gateway | Chart `actions-gateway-2.2.1-rc.1`; `git diff v2.2.1-rc.1 v2.2.1 -- cmd/ charts/` is empty | Read |

### The scores on the node under test

The worker for the first job landed on `gke-gag-dogfood-workers-25afbc61-z57t`, a fresh node: boot ID `36fce847-cf75-4e15-9cd8-ca86091167c9`, e2-standard-4 Spot, Container-Optimized OS, kernel `6.12.114+`, kubelet `v1.36.6-gke.1146000`, capacity 16773103616 bytes, `kubeReserved` 2150Mi, so `L` is 13.522 GiB (computed) as on 2026-12-13's node.
`oom_score_adj` was read from `/proc` by a node debug pod, deleted before anything else ran on the node:

| Container | 2026-12-13 | 2026-12-29 |
|---|---|---|
| oom-reporter agent (uid 65532) | 996 | **-997**, read |
| oom-reporter log-reader (uid 0) | 998 | **-997**, read |
| Metrics collector `prometheus` | 999 | 999, read |
| Collector's `config-reloader` | 999 | 999, read |
| The runner, 5696Mi requested | 644 | 644, computed |

So on this node the only containers computed above the runner are the metrics collector's two, and arm 2's prediction for the agent becomes that it is not killed.
That is a prediction from the scores; no fill tested it.

### Why the run stopped

The probe job never ran, on two pushes.
First, jobs from two runs this one did not push reached the set: `unit-test` 52169824193 and `integration-test` 52169826914, dispatched by `scripts/dogfood/start.sh` on 2026-12-27 and on their second attempt, which the AGC released when it started at 01:02:11.
They held its eight worker slots, and the workers pool scaled to eight nodes.
The plan's abort rule covers that case; Karl decided to cancel both and go on, and both read `cancelled` at 01:29.

With the set clear, no job reached a runner.
The second push's job was assigned at 01:43:08 and got a worker at 01:43:09, whose runner logged `Listening for Jobs` and received nothing; GitHub listed the runner `online` and not busy, cancelled the assignment at 01:48:08, and re-assigned it to a new worker that did the same.
The first push's job had gone the same way after the stranded runs cleared.
Run 52169824193's first attempt shows the set has run no job since at least 2026-12-27 20:53: its 13 jobs on it waited about a day and were cancelled.
The cause was read on 2027-01-01 (Q1554): the workers ran `dogfood-runner:2.337.0`, and GitHub's end date for runner 2.337.0 is 2026-12-25 15:32, after which it sends that version no jobs ([how to read it](../operations/troubleshooting.md#when-github-stops-sending-jobs-to-a-runner-version)).
With no job holding 2 GiB on the node there was no runner to fill against, so the run stopped under the plan's abort rule, with no filler pod created.

### What was cleaned up

The node debug pod, both probe runs (cancelled), and the branch `claude/q1475-probe-run` (deleted; the API reads 404).
`stop.sh` drained the workers and took the system pool to 0, and the lease was released; the reporter stays installed at 2.2.1.
At 03:57 the cluster listed no nodes, and `ops.sh at-rest` read no Compute Engine instances.
The `ci` set's sizing read 694 samples, up from 667 at the start, with its recommendation unchanged (5696Mi request, 7936Mi limit, p95 5647Mi), though no job ran.
Dogfood was up from 01:00 to about 03:57, two hours longer than the run needed, because the first `stop.sh` call failed for want of `REPO` and was not re-run until 03:52.

### What is still unmeasured

- Whether the agent outlives a twelve-process fill on GKE, and so the runner's reason (`PodsLimit` or `LogPodsLimit`), the time to it, and what the AGC does with it.
- What the kernel kills once the agent sits at -997: the scores say the metrics collector's two containers, then the runner.
- The re-run needs a scale set that runs jobs, which dogfood has again since its worker image moved to runner 2.339.1 on 2027-01-01 (Q1554).

## What else dies, and what is lost meanwhile

Arm 1 is expected to kill the filler alone.
Arm 2 is expected to kill, on that node, each container R0 lists above the runner, more than once where the fill outlasts their restart: the metrics collector, so that node's Managed Prometheus series have a gap; and the reporter's agent and kernel-log reader, so a kill on that node while they are down is read late or not at all.
Nothing on another node is touched: the fill is bound by that node's `kubepods`.
The node is Spot and disposable, behind a taint that keeps everything but workers and DaemonSets off it.

## Mutations

Environment, every command: `PROJECT=actions-gateway-dogfood CLUSTER=gag-dogfood ZONE=us-east1-b REPO=actions-gateway/github-actions-gateway`, `CTX=gke_actions-gateway-dogfood_us-east1-b_gag-dogfood`, and `KUBECONFIG` a file in the session's scratchpad, as Q1316's.

| # | Command | Changes |
|---|---|---|
| 0a | `gcloud container clusters get-credentials $CLUSTER --project=$PROJECT --zone=$ZONE` | Writes the `KUBECONFIG` file |
| 0b | Take the release gate's lease, [as Q1316 did](q1316-dogfood-reproduction.md#the-lease), holder `q1475-node-fill-<epoch>` | Creates `default/actions-gateway-release-gate` |
| 1 | `scripts/dogfood/ops.sh pool-scale default-pool <n>`, `<n>` from `required_system_nodes` | System pool up: the GMC, the always-on gateways' AGCs, the reporter's controller |
| 2 | `git push origin HEAD:claude/q1475-probe-run`, one push per run | One workflow run; the `workers` pool scales 0 to 1 |
| 3 | `kubectl --context $CTX -n gag-dogfood apply -f fill.yaml`, per run, after R0 | The filler pod |
| 4 | `kubectl --context $CTX -n gag-dogfood delete pod q1475-fill` after each run, its log read first; `gh run cancel` on the job if it is still running | Removes them |
| 5 | `git push origin --delete claude/q1475-probe-run` | Removes the branch |
| 6 | `GAG_ROUTE_VARS=0 scripts/dogfood/stop.sh`, only where the system pool read 0 before step 1 | Drains every tenant's workers, then the system pool to 0 |
| 7 | Release the lease, as Q1316's | Deletes the Lease |

The reporter, its values and the gateway are not changed, and nothing of theirs is restarted by hand.
Steps 1 to 3 are joined to the lease check with `&&`, as Q1316's were; 4 and 5 remove by name only what this run made and are not.

**Before step 0b**, read-only: the active project, `scripts/dogfood/ops.sh at-rest`, each pool's node count, the lease, pods in `gag-dogfood`, queued or running runs on `gag-ci-scaleset`, and the `ci` set's `status.sizingRecommendation`.
Any lease, worker or queued run means the cluster is taken: stop, with nothing taken.
After 0b the pods and the queued runs are read once more, since something can start between; a stop there releases the lease and does nothing else.

The probe jobs enter the `ci` set's sizing samples: about six jobs at 2.3 GiB beside 559 samples (read 2026-12-13), with an observed p95 of 5647Mi, so they are not expected to move it; the restore reads `status.sizingRecommendation` again and the record gives both.

## Abort

Stop, run the restore, and report what was read, on any of:

- the lease is gone or another's, or a job this run did not push reaches `gag-ci-scaleset`;
- the filled node is `NotReady` for 3 minutes;
- a container on any node other than the filled one restarts during a fill;
- Spot preemption twice;
- 3 hours from step 1.

The pool's own kills on the filled node are expected and are not an abort.

## Restore

1. Step 4 for any filler pod left, cancel any probe run, then step 5, whoever holds the lease.
   Where the lease reads another holder, stop here and report.
   Where there is no lease, take it again; if that fails, the same.
2. Step 6 where it applies; where its drain times out, read what it reports and re-run it, and never `SKIP_DRAIN=1`.
3. `scripts/dogfood/ops.sh at-rest`, against the reading taken before step 0b; the `workers` pool scales to 0 on the autoscaler's schedule, so it is read again 35 minutes later.
4. Step 7 once the pools are back; where a drain did not finish, the lease is kept and the report says so.

The reporter stays installed: the restore leaves it as the lease found it.

## Time and cost

Estimated, not measured: 20 minutes to bring the system pool up and read the install, about 15 minutes a run, from the worker's scale-up to the filler's end, four runs, 20 minutes to restore: about 1 hour 50 minutes with the lease held, and 2 hours 20 with the fifth and sixth runs.
One `e2-standard-4` Spot node and two `e2-standard-2` system nodes for 3 hours is under $2 at the rates Q1316 cites for its sizes ([Q1316's listing](q1316-dogfood-reproduction.md#time-and-cost)); the `e2-standard-4` Spot rate was not read.

## How the mutations get through prod-guard

prod-guard denies steps 0b, 3, 4 and 7 on this cluster, which it classifies as production (`.claude/prod-guard.json`), and its only route to a prompt is an override prefix (prod-guard 2.10.0's README, read in the installed plugin).
The maintainer decided on 2026-12-13 that this run prefixes those commands, and only those, with `PROD_GUARD_SESSION_OVERRIDE=q1475-node-fill`, and answers the one prompt the first raises; Q1436 took a session grant the same way.
Any other mutation the run turns out to need is a new question, not something the grant covers.
Nothing is added to any allowlist or settings file.

The venue move to the standing tenant was put to the maintainer as described [above](#the-venue-and-why-it-is-not-the-rows) and drew no objection.
