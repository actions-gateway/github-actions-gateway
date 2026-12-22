# Q1408: the pods'-limit reproduction, planned

> **Status: planned, not run.** Nothing on the cluster has been created, changed or deleted for it.
> It needs Karl's approval of the [mutations](#mutations) first.

## What it decides

[Q1408](../queue/Q1408.md) proposes to re-run a job whose runner was killed when the memory limit all pods on a node share ran out (`PodsLimit`), where nothing says the tenant caused it.
[The design](q1403-oom-kill-reporter.md#the-re-run-class-a-follow-up) gives three conditions: no tenant pod on the node past Pod Security `baseline`, the victim within its memory request, and no other pod of its tenant over its own.
Use is judged by `memory.peak`, the kernel's record of a cgroup's highest use, page cache included.
This run is reading 9 of that design, and asks:

1. On a node with no tenant pod past `baseline`, does a neighbour's fill read `PodsLimit`, and does `memory.peak` against the request tell it from a fill the victim caused?
2. Does a real CI job stay within its request by `memory.peak` at all?
   If not, the class never fires on this set.
3. Can a privileged job's `--cgroup-parent` container make the same reading with every pod within its request, and does it leave any trace once its pod is gone?

**What is already read does not answer it.** [Q1436](q1403-oom-kill-reporter.md#what-to-measure-first) read one `PodsLimit` runner kill on this node pool and [Q1475](q1475-node-fill-split.md) three `LogPodsLimit`, but Q1475's filler was in the tenant's own namespace, which the class must refuse, and no run here has compared `memory.peak` with requests.
Q1436's record does not say where its filler ran.

## What the class needs that is not there today

Read from the chart and code at `fe3dfac55`; the two cluster roles and the reporter's Role were also read on dogfood on 2026-12-22 and match.

| Condition | What the AGC has | What is missing |
|---|---|---|
| Other tenants' pods on the node | `pods` through a RoleBinding in its own namespace. Its only cluster-wide reads are `clusterrunnertemplates` and `runtimeclasses` | Every other namespace's pods. Granting that to each tenant's AGC would show it every tenant's pod specs, so the AGC should not be the one to judge |
| Which namespaces are tenants', and which share a tenant | Nothing: no `namespaces` read | A read of Namespaces, and a definition of "same tenant" that nothing records today |
| Each pod's peak memory | `metrics.k8s.io` samples, own namespace, working set and not peak | `memory.peak` is read by nothing: not the AGC, not the reporter's agent. It must be sampled before the kill, since the cgroup goes soon after |
| A set-wide breaker | Exists: `classBreakers` in `oom_class.go`, one per set and cause, needs no grant | `PodsLimit` is withheld ahead of it today. It opens above 10 runs in 10 minutes, and one full node on a set of 8 workers is unlikely to reach that |
| One re-run per job | `same_class_again` reads the raised memory limit an earlier kill recorded | This class raises nothing, so it needs a record of its own |
| `PodsLimit` that is not a mistaken name | The condition's reason only | Two shapes [name it wrongly](q1403-oom-kill-reporter.md#where-it-names-the-wrong-limit). The reporter keeps a disagreeing kernel line as words, which the AGC does not read, so the agreement would have to become a fact in the condition |

**The likeliest home is the reporter**, whose agent sees every cgroup on the node: the agent would report peaks, and its controller would write a verdict the AGC reads.
That controller also lacks a grant today: it reads pods only in the namespaces its values list (`gag-dogfood` here), so it would need every tenant namespace, or `allNamespaces`, plus Namespaces.
So the build is a new cluster-wide read in one component, not a change inside the AGC alone, and larger than the row's M suggests.

## Venue

**One node of the `workers` pool at a time**, with the standing tenant `gag-dogfood` (`baseline` enforced, runner label `gag-ci-scaleset`) supplying the victim.
It is where the installed reporter runs and writes.
A node is a Spot `e2-standard-4`, 16 GiB, whose shared pods' limit `L` was computed at 13.52 GiB in Q1475.

What else runs there: only DaemonSets (metrics collector, network agent, the reporter's agent and the like), because the pool's `dedicated=workers` taint keeps other workloads off.
A second CI worker does not fit beside the first (3 CPU requested of about 3.9), and ordinary CI does not route here.
The AGCs, the GMC and the reporter's controller are on `default-pool`.

**The second half does not use the e2e pool.** A hand-made pod with `privileged-dind`'s Docker sidecar image and privilege stands in for another tenant's privileged job on the same `workers` node.
That keeps the reporter and a `baseline` victim in the reading, and avoids switching the e2e tenant's overlay.
Its cost is a privileged pod on a pool that has none today, which is the part of this plan most worth Karl's attention.
The alternative is the real template on the e2e pool: about 45 minutes more, no reporter there, and a victim the class can never reach.

## What is created

| Object | Where | What it is |
|---|---|---|
| Namespace `q1408-neighbour`, Pod Security `baseline` | Cluster | The other tenant. It carries no gateway label, so the GMC ignores it |
| Namespace `q1408-probe`, Pod Security `privileged` | Cluster | Holds the reader and the privileged stand-in |
| DaemonSet `q1408-read` | `workers` nodes | Reads each pod's `memory.peak`, `.current`, `.events`, `.events.local` and anonymous memory every 250 ms. Uid 65534, no capabilities, `/sys/fs/cgroup` mounted read-only, no API token. Requests equal limits, so the kernel kills it among the last |
| Pod `q1408-fill` | `q1408-neighbour`, on the victim's node by name | The filler: 6Gi requested, no limit, non-root |
| Pod `q1408-dind` | `q1408-probe`, on the victim's node by name | `docker:28-dind`, privileged, 3Gi requested and 4Gi limit. A second container starts one filler with `--cgroup-parent` under the pods' root |
| Branch `claude/q1408-probe-run` | GitHub | One push-only workflow with `permissions: {}`. Its job holds memory on `gag-ci-scaleset`, and does nothing on a re-run attempt |

Every filler has a fixed total, holds it 30 seconds and exits, and its pod has a 5-minute deadline.

## Readings

| ID | Runs | What is done | Predicted |
|---|---|---|---|
| P | 1 | The two dispatches `start.sh` makes (`unit-test.yml`, `integration-test.yml`, routed to `gag-ci-scaleset`), no fill. Each job's `memory.peak` against its request | Unknown. Page cache counts, so many jobs may pass their request without needing the memory |
| A1 | 2 | The runner holds 5248Mi, within its 5696Mi request. The neighbour fills to about 10 GiB in four processes, over its 6Gi | The runner dies, `PodsLimit`; its peak is within its request, the neighbour's is over. The AGC withholds as `above_container` |
| A2 | 1 | The runner holds 7372Mi, over its request and under its limit. The neighbour uses 5.8 GiB, within its 6Gi | The same kill and the same `PodsLimit`; the runner's peak is over its request, the neighbour's is not |
| B | 2 | The runner as in A1. `q1408-dind`'s container fills about 10 GiB under the pods' root. In the second run the pod is deleted right after the kill | `PodsLimit` with **every** pod within its request, so only the Pod Security condition refuses it |

The order is P, A1, A1, A2, B, B, so no privileged pod exists until the first half is done.

A1 holds 5 GiB rather than Q1475's 2 so that the reporter's agent survives.
Computed at `L` = 13.52, the runner then scores 13.83 against 13.59 for the metrics collector, 13.52 and 13.50 for the reporter's two containers, so the runner goes first.
The fix that protects the agent by priority class (#2592) is in no release and is not on the cluster.

**Before each fill**, the run reads the node and stops unless the runner is holding its memory, every container is ready with no restart in 10 minutes, no other worker is there, and the scores recomputed from the live pods still put the runner first.
Totals are recomputed from those figures.

**For every kill** it reads: the victim's status, condition and Events; each pod's peak and request; `oom` at the pod and at the pods' root; the Node's Events, which carry the kernel's line; what the AGC logged and withheld; and when each cgroup went.
**For B** it also reads whether the container's cgroup, or memory charged to it, is still there after the pod is gone, and whether the pod was still listed when the condition arrived.

## Which result rules the class out

| Result | Conclusion |
|---|---|
| A1 does not read `PodsLimit` from the counters with the agent alive, in both runs | **Ruled out**: the fact the class keys on does not arrive |
| A1's runner shows a peak over its request though its job held less | **Ruled out as designed**: `memory.peak` refuses the case the class is for |
| A1 and A2 do not differ by peak against request | **Ruled out**: nothing separates a neighbour's fill from the victim's own |
| Most of P's jobs peak over their request | **Ruled out for `Throughput` sets like this one**, since the class would almost never fire. What is left is `Binpack`, whose request equals its limit, and Karl decides whether that is worth a build |
| B leaves its cgroup or its memory behind, or its pod is gone before the condition arrives | A check of the node's pods *at the time of judging* is not enough. The class needs a record of which pods the node held, or it is ruled out on any node a privileged job can use |
| B does not read `PodsLimit`, or shows a pod over its request | The Pod Security condition may be stricter than needed. This does not rule the class out |
| A1 reads as predicted twice, A2 differs, P mostly stays within, B leaves nothing | **Supported**, with the grants [above](#what-the-class-needs-that-is-not-there-today) still to be agreed |

A reading that does not happen (no kill, a kill of something else first, the node lost) is repeated once and then reported unread.

## Blast radius

- **The fill is bounded by one node's pods' limit.** B's container is placed under that same limit, unlike Q1316's lost-node fill, whose containers were outside it.
- **On that node, expect damage.** The metrics collector may be killed, leaving a gap in that node's metrics.
  Q1475 saw the node `NotReady` for 10 to 21 seconds in four of six fills and one pod evicted.
  Losing the Spot node is the worst expected case.
- **B's risk is different in kind.** A privileged pod has root's reach over its node.
  It runs only this plan's script on a pinned image, has no API token, and is on the node for minutes.
- **The CI tenant sees** a few probe jobs in its sizing samples, beside 565 already there.
  Its recommendation is read before and after.
- **No change** to the reporter, the gateway, any chart, Secret, node pool setting or repository variable.

## Mutations

Every command names its context or project.
`CTX` is `gke_actions-gateway-dogfood_us-east1-b_gag-dogfood`.

| # | Command | Changes |
|---|---|---|
| 1 | Create the Lease `default/actions-gateway-release-gate`, [as Q1316 did](q1316-dogfood-reproduction.md#the-lease) | Keeps a release gate off the cluster meanwhile |
| 2 | `scripts/dogfood/ops.sh pool-scale default-pool <n>`, `n` from `required_system_nodes` | System pool up from 0 |
| 3 | `kubectl --context $CTX apply -f` the two namespaces and the DaemonSet | As above |
| 4 | `gh workflow run` for `unit-test.yml` and `integration-test.yml`, as `start.sh` does | P: about 15 jobs; `workers` scales up, to 8 nodes at most |
| 5 | `git push origin HEAD:claude/q1408-probe-run`, one push per kill reading | One job, one worker node |
| 6 | `kubectl --context $CTX apply` then `delete` of `q1408-fill` (A1, A2) or `q1408-dind` (B) | The fills |
| 7 | `gh run cancel` on the probe's own run where it is still going | Ends it |

prod-guard refuses 1, 3, 6 and the cleanup's deletes on this cluster.
The way through is its session override, `PROD_GUARD_SESSION_OVERRIDE=q1408-pods-limit`, on those commands alone, as Q1475 was granted; it is Karl's to give.

**Before step 1**, read-only: the cluster at rest, no lease, no worker, nothing queued for `gag-ci-scaleset`.
Any of those means it is taken: stop.
The `ci` set's status said "1 job(s) assigned" at rest on 2026-12-22, and what that job is was not read; it is settled before step 5.

## Abort

Stop and clean up on any of: the lease is gone or another's; a job this run did not start reaches `gag-ci-scaleset`; the filled node is `NotReady` for 3 minutes; a container on any other node restarts during a fill; two Spot preemptions; or 3.5 hours from step 2.

## Cleanup

1. Delete `q1408-fill` and `q1408-dind`, cancel any probe run, then delete both namespaces, which takes the DaemonSet, and the branch.
   These go whoever holds the lease, since they remove only what this run made.
2. Any node that ran `q1408-dind` takes no more work: the `workers` pool returns to 0 and the autoscaler deletes it, which also removes anything B left in its cgroup tree.
3. If the lease is still this run's, `GAG_ROUTE_VARS=0 scripts/dogfood/stop.sh`, which drains workers and returns the system pool to 0.
4. `scripts/dogfood/ops.sh at-rest`, again after 35 minutes for the `workers` pool, then release the lease.

## Time

Estimated from Q1475's run, not measured: 20 minutes to start, 25 for P, 15 for each of five kill readings, 20 to clean up, so **about 2 hours 20 minutes with the cluster held**, 3.5 hours at most.
Cost is estimated at a few dollars: up to eight Spot nodes for P, one after it.
The lease blocks a release-candidate gate for that time, so the run fits before the candidate is cut or after its validation, and not beside Q1485's probe.

## Not verified

- **B's mechanism is from source.** Whether `--cgroup-parent` can name a cgroup under the pods' root, on this node image and with systemd owning that tree, has not been tried anywhere.
  A rehearsal of B and of the scripts on a throwaway local kind cluster should come first; if it fails there, B is dropped or redesigned before the cluster is touched.
- The manifests and scripts are not written.
  They come out of that rehearsal, and are added here before step 1.
- The kill order and totals are computed from Q1475's figures.
