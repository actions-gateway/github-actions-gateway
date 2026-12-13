# Q1475: one process or many, filling a node, planned

> **Status: Planned, not run.** Nothing here has touched the cluster; every reading of it below is a read-only one taken on 2026-12-13, with the cluster at rest.
> The run waits on [two answers](#open-before-the-run) that are the maintainer's.

## What it decides

When a pod over its request fills the limit a node's pods share, the kernel kills the process with the highest score: its resident memory plus `oom_score_adj` thousandths of that limit (`oom_kill.c`, v6.12, read for [Q1316](q1316-dogfood-reproduction.md#kill-order-computed)).
The kubelet sets a Burstable container's `oom_score_adj` from its memory request alone, and its own comment says the heuristic "won't work if a container has many small processes" (`pkg/kubelet/qos/policy.go`, v1.35.5, read 2026-12-13 for [Q1475](../queue/Q1475.md)).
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

1. Prints its own `oom_score_adj` and the node's `MemTotal`.
2. Forks one child per size; each allocates its size in 16 MiB steps, all children at a rate proportional to their size, so every arm reaches `T` together at an aggregate 200 MiB/s.
   The total takes about `T / 200` seconds.
3. Every 0.5 s, the parent prints each child's pid, `VmRSS` and `oom_score_adj`, and each child's exit status as it happens.
4. Holds `T` for 120 s, then the children exit and the pod ends `Succeeded`.

Unlike Q1316's filler, **it does not stop at a kill**: a child the kernel kills is reported and not replaced, and the others go on to their size.

The worker job, `q1475-probe.yml` on a throwaway branch `claude/q1475-probe-run`, push-only with `[q1475-probe]` in the message and `permissions: {}`, runs one job on `gag-ci-scaleset` that:

- does nothing on a run attempt above 1, so an AGC re-run repeats no reading;
- prints, every second, each of its container's processes' pid, `comm`, `oom_score_adj` and `VmRSS`;
- after 30 s, holds 2 GiB in one process (`{ head -c 2048M /dev/zero; sleep 900; } | tail > /dev/null`, Q1436's hold), for 15 minutes.

Its log streams to GitHub, so what it printed before a kill survives the kill, up to the stream's last flush.

## Order and number of runs

Arm 1, arm 2, arm 1, arm 2, each on a fresh worker job, so each arm runs twice and the two alternate.
A fifth and sixth (arm 1, arm 2) run only where the first four end inside 2 hours of step 1.
The record says how many times each arm ran, and on which node.

## R0: the node's own scores, before each fill

Read once a worker is `Running` and its step has held 2 GiB for 30 s, and before the filler starts:

- **The runner's**: its processes' `oom_score_adj` and `VmRSS`, from the job's log; `rss_r` is the largest, which is expected to be the holding `tail`.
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

**R0 is a gate.** The fill does not start, and the run is recomputed, where: the runner's processes are not at one `oom_score_adj`; `adj_f` is not below `adj_r`; `θ − 0.5 GiB` is below 0.5 GiB, so arm 2 would need tiny processes; or another worker is on the node.

## Predicted

Written before the run, from the formula and the R0 figures above; the record keeps these lines as they are.

**Arm 1.** The filler's one process passes every other score by several GiB once it holds about 40% of `L` (computed: it then outscores a container at 994), which is long before the limit.
So the **first kill is the filler**, `OOMKilled` 137, the pod `Failed`, and **nothing else dies**: the runner's job runs on to its end, and no DaemonSet container restarts.
The reporter is untouched by the fill, so the filler's pod gets `oom.actions-gateway.com/fill` with `PodsLimit` and an `OOMPodsLimit` Event within seconds.
The AGC does nothing: no worker died.

**Arm 2.** No filler process reaches `θ`, so the kernel goes down the scores: **first every container R0 lists above the runner**, each `OOMKilled` and restarted by its kubelet, then **the runner**, `OOMKilled` 137, pod `Failed`; **no filler process dies**, and the filler holds `T` to its end.
The containers expected above the runner are the small-request DaemonSet ones that are not node-critical: from Q1316, the metrics collector and its config reloader (read there at 999), and **the oom-reporter's own agent and kernel-log containers**, which request 64Mi and 32Mi with no priority class (`charts/oom-reporter/values.yaml`, read) and so compute at about 996 and 998.
So the reporter is expected to be killed by the fill before the runner is, and to be restarting when the runner dies.
Its reading of the runner is therefore **not predicted**; the two outcomes and what the AGC does with each are written down instead:

- A counter reason, `PodsLimit`, on the runner within 30 s of its end: the AGC withholds as `above_container` and raises `EvictionRerunWithheld`, as Q1436 read.
- No counter reason by then: the AGC acts as it would with no reporter (`oom_reason_wait.go`, read), raising the runner's limit and asking GitHub to re-run the job, and the reporter's later answer, if any, is a `Log` reason from the kernel log, as Q1436's kill with no agent read `LogContainerLimit` 25 s after it.

Neither arm is predicted to evict a pod, to raise the kubelet's `SystemOOM` Event, or to take the node `NotReady`: the fill stops at `kubepods`' limit, about 2.6 GiB under the node's memory (computed), as Q1316's four did with every node staying ready.

**A result that contradicts either is as useful as one that confirms it.** What the record cannot use is a pair of runs whose arms differed in more than the split, so anything that differed is written beside the result.

## What each kill records

For every kill, in order, side by side, each figure marked read, measured or computed:

| Source | How it is read |
|---|---|
| The pod's container status: `reason`, `exitCode`, `finishedAt`, `restartCount` | `kubectl get pod -w -o json`, started first, every line stamped on arrival |
| The Node's Events: `SystemOOM`, node-problem-detector's `OOMKilling` | `kubectl get events --field-selector involvedObject.kind=Node,involvedObject.name=<node> -w`, stamped |
| `container_oom_events_total` for the victim | The kubelet's cAdvisor metrics through the node proxy, read before the fill and 60 s after it ends |
| The kernel's `oom-kill:` line, and the `Killed process … anon-rss … oom_score_adj` line | The reporter's report as the agent logs it, and node-problem-detector's `OOMKilling` message, which carries the second line |
| The reporter's condition and `OOM<reason>` Event, and the delay from the container's `finishedAt` | `kubectl get pod -o json` and the namespace's Events, stamped |
| What the AGC did | Its log's `scale-set job failed` lines, `PlatformFaultOnFailedJob` and `EvictionRerunWithheld` Events, and whether a run attempt 2 appeared |
| Scores at the kill | The victim's `oom_score_adj` and `anon-rss` from the kernel's line; every survivor's from the last filler and job samples before the kill |

And for each run: whether the filler was ever among the killed, the filler's summary line, and the order of every kill on the node in the fill's window.

## The standing install, first seen

Nothing of the kept install has been seen with nodes up (#2582's session; read again 2026-12-13: no nodes, the release `deployed`, `status.oomRetryPolicy` `AssumeContainerLimit`, since the GMC has not run since the install).
The run records, once the system pool is up and before the first fill: whether the controller and each agent are `Running`, on which pool; what `status.oomRetryPolicy` resolves to, and whether the AGC restarted to take it; and anything left `Pending` on the system pool, with its reason.
`UseReportedLimit` not resolving is not an abort, and is written down, since arm 2's AGC reading then reads `AssumeContainerLimit`'s behaviour instead.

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

**Before step 0b**, read-only: the active project, `scripts/dogfood/ops.sh at-rest`, each pool's node count, the lease, pods in `gag-dogfood`, and queued or running runs on `gag-ci-scaleset`.
Any lease, worker or queued run means the cluster is taken: stop, with nothing taken.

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
2. Step 6 where it applies; where its drain times out, read what it reports and re-run it, and never `SKIP_DRAIN=1`.
3. `scripts/dogfood/ops.sh at-rest`, against the reading taken before step 0b; the `workers` pool scales to 0 on the autoscaler's schedule, so it is read again 35 minutes later.
4. Step 7 once the pools are back; where a drain did not finish, the lease is kept and the report says so.

The reporter stays installed: the restore leaves it as the lease found it.

## Time and cost

Estimated, not measured: 20 minutes to bring the system pool up and read the install, about 15 minutes a run, from the worker's scale-up to the filler's end, four runs, 20 minutes to restore: about 1 hour 50 minutes with the lease held, and 2 hours 20 with the fifth and sixth runs.
One `e2-standard-4` Spot node and two `e2-standard-2` system nodes for 3 hours is under $2 at the rates Q1316 cites for its sizes ([Q1316's listing](q1316-dogfood-reproduction.md#time-and-cost)); the `e2-standard-4` Spot rate was not read.

## Open before the run

1. **Who runs the direct `kubectl` mutations.** prod-guard denies steps 0b, 3, 4 and 7 on this cluster, which it classifies as production (`.claude/prod-guard.json`), and its only route to a prompt is a `PROD_GUARD_OVERRIDE` or `PROD_GUARD_SESSION_OVERRIDE` prefix (prod-guard 2.10.0's README, read in the installed plugin).
   Q1436 took a session grant that way.
   The brief for this run says never to set a guard's override variable, so either the maintainer grants that prefix for this run, or runs those commands by hand.
2. **The venue.** The run as planned uses the standing tenant rather than the row's e2e pool, for the reasons [above](#the-venue-and-why-it-is-not-the-rows); a maintainer who wants Q1316's node shape instead is asking for the rejected option.
