# Q1408: the pods'-limit reproduction

> **Status: partly run.** [P](#p-the-reading) was read on dogfood on 2026-12-22 and the shapes were [rehearsed on kind](#the-rehearsal).
> A1, A2 and B have not run on dogfood, and no approval for them exists.

**Where it stands: P did not rule the class out, and the class is out of v2.2.0.** One CI job of 16 passed its request by `memory.peak`, under the line fixed beforehand, so peak memory can still be the test for a `Throughput` set like this one.
That was not the expected answer: this plan had P as the reading most likely to end the class.
What stands against a build is its cost and its reach.
It needs [new cluster-wide reads and a peak nothing collects today](#what-the-class-needs-that-is-not-there-today), and the plan docs record no ordinary CI job killed at this limit, only probes' runners.
[The version that needs no peak](#the-version-without-memorypeak) is safe and reaches almost no job.

## The version without `memory.peak`

Suggested in review on 2026-12-22: re-run only where every container of the victim, and of its tenant's other pods on the node, has a memory limit equal to its request.
None can then pass its request, so there is no peak to read.

**The safety argument holds.** Each container is capped at its request, page cache included, so neither the victim nor a sibling can be the one over.

**The value does not, because the kernel hardly ever kills such a pod at this limit.** It kills the process with the highest score: resident memory plus `oom_score_adj` thousandths of the limit.

| How the runner's limit comes to equal its request | Can it be the victim? |
|---|---|
| `Binpack`, the one profile that sets it | **Not unless the job raises its own score.** It sets CPU the same way, so the pod is `Guaranteed` (read on dogfood, [2026-11-24](q555-automatic-recovery-design.md#readings-from-the-binpack-turn-up-2026-11-24)) and scores -997. On a 13.5 GiB limit a runner holding 8 GiB scores -5.5 GiB, while every process of a `Burstable` pod scores above 0 (computed). The neighbour that is over its request is such a pod, so it goes first. A process may raise its own `oom_score_adj` with no privilege, and its children inherit it, which would undo this; whether common CI tools do is not measured |
| `Throughput`, and so dogfood's `ci` set | Mostly it does not qualify: its limit is above its request. Three settings can make them equal, with no CPU limit (read in `runnerset_sizing_profile.go`, not run): a history that reaches `maxRequests.memory`, `limitHeadroomPercent: 100`, or a template's pod-level memory limit no higher than the request. Each joins the row below |
| A hand-written template with equal memory and no CPU limit, under `Static` or `NodeShare` | **Sometimes**, as below |

For that last shape, the runner goes first only while the neighbour's largest process is smaller than the figure here, in GiB.
Computed for dogfood's node, a neighbour requesting 6 GiB, and half the runner's memory in its largest process:

| Runner's request and limit | 1 | 2 | 4 | 6 | 8 |
|---|---|---|---|---|---|
| Neighbour's largest process must be under | 4.8 | 4.5 | 3.7 | 3.0 | 2.3 |

Beside a neighbour requesting 2 GiB those fall to 1.4, 1.0, 0.3, and never for 6 and 8.
So a small runner beside a large neighbour made of many processes can be killed.
How many installs run that shape is not known.
The only `PodsLimit` kills of a runner on dogfood's record are probes built to cause them ([read 2026-12-13](../../deploy/dogfood-oom-reporter/README.md#reading-the-kills-later)).

This also closes the fallback the design left: `Binpack` meets the victim's condition "by construction", and is not the victim unless the job raises its own score.

**The cluster-wide read it still needs** is the Pod Security condition's, for other tenants' pods on the node.
The AGC can check the victim and its siblings itself, from its own namespace.

- The reporter's `allNamespaces` opt-in covers the read of pods: it grants `get`, `list` and `watch` on every namespace's.
  With a `namespaces` list it does not, and the class would have to refuse.
- It does not say which namespaces are tenants', and system DaemonSets are privileged on every node.
  That needs a chart value naming the platform's namespaces, or a new read of Namespaces.
- It sees pods that exist.
  A privileged pod deleted before the judgement is missed unless the controller remembers each node's pods, and a restart loses that.

## The shorter run

If the `memory.peak` version is still wanted, **P is the only reading to take first**: no fill, no kill and no privileged pod.
It asks whether ordinary CI jobs stay within their request by `memory.peak`.
If most do not, the class is ruled out for `Throughput` too, and nothing is left for it to reach.
If most do, A1 and A2 come back as a second request, with [the full table](#mutations).

**The line, fixed on 2026-12-22 before any reading.** A job's pod is *over by peak* where `memory.peak` passes the pod's memory request, and *over by need* where the highest anonymous memory sampled, every 250 ms, does.
Only jobs not over by need are ones the class is for.
`memory.peak` is ruled out as the test where at least half of those are over by peak, among all of them or among those that held 1 GiB or more, whichever is worse.
Fewer than 10 jobs read is no reading.

The reading stops 75 minutes after the lease is taken, on a job this run did not start, or on the lease being lost.

| # | Command | Changes |
|---|---|---|
| 1 | Create the Lease `default/actions-gateway-release-gate`, [as Q1316 did](q1316-dogfood-reproduction.md#the-lease) | Keeps a release gate off the cluster meanwhile |
| 2 | `scripts/dogfood/ops.sh pool-scale default-pool <n>`, `n` from `required_system_nodes` | System pool up from 0 |
| 3 | `python3 render.py base pool='{"cloud.google.com/gke-nodepool":"workers"}' \| kubectl --context $CTX apply -f -` | Namespaces `q1408-neighbour` and `q1408-probe`, and the read-only DaemonSet |
| 4 | `gh workflow run unit-test.yml` and `integration-test.yml`, each with `-f target_gag=true -f runner='"gag-ci-scaleset"' --ref main` | About 15 ordinary CI jobs; `workers` scales up, to 8 nodes at most |
| 5 | `kubectl --context $CTX delete namespace q1408-neighbour q1408-probe`, once the logs are read | Removes step 3 |
| 6 | `GAG_ROUTE_VARS=0 scripts/dogfood/stop.sh` | Drains workers, system pool to 0 |
| 7 | Release the Lease | Removes step 1 |

prod-guard refuses 1, 3, 5 and 7 without its override.
Estimated at 1 hour 5 minutes with the lease held: 20 to start, 25 for the jobs, 20 to clean up.

### P: the reading

Taken on 2026-12-22, 17:54 to 18:20 UTC, on `main` at `fe3dfac55`: unit-test run `51129698754` and integration-test run `51129709412`, 16 jobs on eight `e2-standard-4` nodes, one job to a node at a time.
Every job's pod requested 5696Mi with a limit of 8470Mi, the figures `Throughput` gives the whole set.
Each was read every 250 ms from before it used memory until its cgroup went.
No job was killed for memory.

| Job | Highest anonymous memory, MiB | `memory.peak`, MiB | Peak, share of request | Over by peak |
|---|---|---|---|---|
| lint (cancelled at its 10-minute limit) | 2483 | 5812 | 102% | **Yes** |
| unit-test | 865 | 5163 | 91% | No |
| coverage | 942 | 4951 | 87% | No |
| integration-test (gmc) | 832 | 4879 | 86% | No |
| integration-test (agc) | 701 | 4773 | 84% | No |
| tidy-check | 178 | 3618 | 64% | No |
| scripts-test (failed) | 2098 | 3397 | 60% | No |
| vendor-check | 188 | 2493 | 44% | No |
| shellcheck | 1311 | 2450 | 43% | No |
| actionlint | 361 | 1645 | 29% | No |
| path-filters | 350 | 1527 | 27% | No |
| semver-floor-sources | 340 | 1517 | 27% | No |
| uses-pinned | 346 | 1503 | 26% | No |
| integration-test (oomreporter) (failed before its tests) | 172 | 1316 | 23% | No |
| publish-digest | 135 | 512 | 9% | No |
| cosign-pin | 133 | 502 | 9% | No |

None was over by need.
By the line, 1 of 16 was over by peak, and 1 of the 3 that held 1 GiB or more of anonymous memory; both are under half, so **not ruled out**.
The line did not say which memory the 1 GiB meant; by peak it is 1 of 14, and the verdict is the same.

What is weak in it:

- **Page cache is most of the peak**, as feared: the five largest peaks held 2 to 7 times their anonymous memory.
  They fit because the request is set for the whole set from its largest job, not because the test ignores cache.
- **The five largest sit at 84 to 102% of the request**, so a slightly lower request would turn the answer.
- **The 1 GiB group is three jobs**, too few to lean on.
- **Three jobs did not finish their work.** lint was cancelled, so its peak may be low, and it was over already.
  The oomreporter job failed downloading Helm, so its row is not that job's use.
  Without it the count is 1 of 15.
- One run of one commit on one set.

It also read the pods' shared limit directly, 14,518,673,408 bytes on some nodes and up to 20 KiB less on others, which Q1475 had only computed.

The cluster was given back as it was found; the reader ran without the `q1408-neighbour` namespace, which P does not use.

**B is dropped from dogfood either way.** It could only show that the Pod Security condition is stricter than needed, and [kind](#the-rehearsal) has shown that it is needed.
What kind cannot show is whether GKE's node image also allows it: there the pods' root is at the top of the tree and not inside a container's, and the runtime's setup is Google's.
The class would refuse such a node whatever the answer, so nothing waits on it.

Everything below is the full run as first planned.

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
So the build is a new cluster-wide read in one component, not a change inside the AGC alone, which is why the row is sized L.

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
| Most of P's jobs peak over their request | **Ruled out for `Throughput` sets like this one**, since the class would almost never fire. Nothing is left then: `Binpack`'s pods are [never the victim](#the-version-without-memorypeak) |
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

## The rehearsal

On 2026-12-22, on a throwaway kind cluster since deleted: `kindest/node:v1.36.1`, kernel 6.12.76, a worker whose pods share 1536 MiB, and the reporter built from `fe3dfac55`.
Sizes were scaled down to fit, and a plain pod stood in for the CI job, so no AGC took part.
One run each, two for B. Peaks and requests are in MiB, read from `memory.peak` and the pod specs.

| ID | Runner killed? | Reporter's reason | Runner's peak / request | The other pod's peak / request |
|---|---|---|---|---|
| A1, the neighbour over | Yes | `PodsLimit` | 486 / 560 | 1224 / 600 |
| A2, the runner over | Yes | `PodsLimit` | 822 / 560 | 711 / 760 |
| B | Yes | `PodsLimit` | 485 / 560 | 118 / 632 |
| B, its pod deleted after the kill | Yes | `PodsLimit` | 486 / 560 | 117 / 632 |

**Peak against request told A1 from A2**, where the reason could not.

**B works, and is hidden from every per-pod check.** `--cgroup-parent` put the container directly under the pods' root, where it used about 1.1 GiB that no pod was charged for.
Every pod was within its request, so only the Pod Security condition would refuse it.

**B left a trace.** Its cgroup directory outlived the pod both times, still showing a peak of 1131 MiB, though its memory was gone (4 MiB of file cache at most).
An agent could look for such a directory, but the job that made it could probably remove it (not tried).
The condition came within 1 second of the kill, before the pod was deleted, so whether a faster exit beats it is still open.

**Page cache alone breaks the victim's condition.** A pod that wrote a 720 MiB file and held 3 MiB of its own read a peak of 754 against a request of 560.
A CI job that writes or reads much data would do the same, so P looked the reading most likely to rule the class out for this set, and [did not](#p-the-reading).

A2's first try peaked about 5 MiB under the limit and killed nothing, so the totals on dogfood keep the margins above.

## Not verified

- B on GKE's node image, where systemd owns the pods' root. kind's node runs systemd too, with the same slice layout one level down.
- The kill order and totals for dogfood, computed from Q1475's figures.
- The probe's workflow, which `actionlint` passes and which has not run.

## The probe

`python3 render.py KIND key=value…` prints a manifest, piped to `kubectl --context $CTX apply -f -`:

| Kind | Arguments |
|---|---|
| `base` | `pool='{"cloud.google.com/gke-nodepool":"workers"}'` |
| `fill` | `node=<node> request=6Gi total=<MiB> n=4 hold=30` |
| `dind` | `node=<node> request=3Gi limit=4Gi total=<MiB> n=4 hold=30` |

The Docker daemon listens on the pod's localhost only, where the shipped template listens on every address.

`reader.py`:

```python
"""Prints each pod's memory use, peak and out-of-memory counts under the pods' root."""
import os, re, sys, time
ROOT, SECS = "/h" + sys.argv[1], int(sys.argv[2])
POD = re.compile(r"pod([0-9a-f_-]{36})\.slice$")

def rd(d, f):
    try:
        with open(f"{d}/{f}") as h:
            return h.read()
    except OSError as e:
        return type(e).__name__

def field(text, name):
    return next((l.split()[1] for l in text.splitlines() if l.startswith(name + " ")), "?")

def sample(d):
    ev, lo = rd(d, "memory.events"), rd(d, "memory.events.local")
    mib = lambda v: str(int(v) >> 20) if v.strip().isdigit() else v.strip()
    return {"cur": mib(rd(d, "memory.current")), "peak": mib(rd(d, "memory.peak")),
            "anon": mib(field(rd(d, "memory.stat"), "anon")), "oom": field(ev, "oom"),
            "kill": field(ev, "oom_kill"), "group": field(ev, "oom_group_kill"), "local": field(lo, "oom")}

def dirs():
    """The root, its pods, and any directory under it that is neither a pod nor a QoS slice."""
    found = {"ROOT": ROOT}
    for base in [ROOT] + [e.path for e in os.scandir(ROOT) if e.is_dir() and re.search("(burstable|besteffort)\\.slice$", e.name)]:
        for e in os.scandir(base):
            if e.is_dir() and not re.search("(burstable|besteffort)\\.slice$", e.name):
                m = POD.search(e.name)
                found["pod:" + m[1].replace("_", "-") if m else "other:" + e.name] = e.path
    return found

def say(what, name, s):
    print(f"{time.time():.3f}", what, name, *(f"{k}={v}" for k, v in s.items()), flush=True)

say("start", "limit", {"max": rd(ROOT, "memory.max").strip(), "uid": os.getuid()})
last, amax, every, end = {}, {}, 0, time.time() + SECS
while time.time() < end:
    now = {n: sample(d) for n, d in dirs().items()}
    for n, s in now.items():
        if s["anon"].isdigit():
            amax[n] = max(amax.get(n, 0), int(s["anon"]))
        s["amax"] = amax.get(n, 0)
    for n in last.keys() - now.keys():
        say("gone", n, last[n])
    for n, s in now.items():
        if n not in last:
            say("new", n, s)
        elif any(s[k] != last[n][k] for k in ("oom", "kill", "group", "local")) and "Error" not in s["oom"] + s["peak"]:
            say("rise", n, s)
        if "?" in s["oom"] or "Error" in s["peak"]:
            now[n] = last.get(n, s)
    last = now
    if time.time() >= every:
        every = time.time() + 5
        for n, s in now.items():
            say("tick", n, s)
    time.sleep(0.25)
```

`fill.py`:

```python
"""Holds TOTAL MiB, split over N processes, for HOLD seconds."""
import os, sys, time
total, n, hold = map(int, sys.argv[1:4])
rate = int(sys.argv[4]) if len(sys.argv) > 4 else 200
print("adj", open("/proc/self/oom_score_adj").read().strip(), "group", open("/sys/fs/cgroup/memory.oom.group").read().strip() if os.path.exists("/sys/fs/cgroup/memory.oom.group") else "?", flush=True)
for _ in range(n):
    if os.fork() == 0:
        held = []
        for _ in range(total // n // 8):
            held.append(bytearray(b"\1") * (8 << 20))
            time.sleep(8 * n / rate)
        time.sleep(hold)
        os._exit(0)
print("filled by", [os.wait()[1] for _ in range(n)], flush=True)
```

`render.py`, whose `runner` kind is the rehearsal's stand-in and is not used on dogfood:

```python
"""Prints the probe's manifests as JSON: render.py KIND key=value..."""
import json, sys
kind, o = sys.argv[1], dict(a.split("=", 1) for a in sys.argv[2:])
here = __file__.rsplit("/", 1)[0]
src = lambda f: open(f"{here}/{f}").read()
PY = o.get("python", "python@sha256:9ef1a599f863231c3d91e941389bfdc4a2d6070557243d54df1a4e57015b960e")
DIND = o.get("dind", "docker:28-dind")
root = o.get("root", "/kubepods.slice")
tol = [{"key": "dedicated", "value": "workers", "effect": "NoSchedule"}]
safe = {"allowPrivilegeEscalation": False, "capabilities": {"drop": ["ALL"]}, "readOnlyRootFilesystem": True}
user = lambda u: {"runAsNonRoot": True, "runAsUser": u, "seccompProfile": {"type": "RuntimeDefault"}}
ns = lambda n, l: {"apiVersion": "v1", "kind": "Namespace", "metadata": {"name": n, "labels": {"pod-security.kubernetes.io/enforce": l}}}
def pod(name, space, spec, deadline=300):
    return {"apiVersion": "v1", "kind": "Pod", "metadata": {"name": name, "namespace": space}, "spec": {
        "restartPolicy": "Never", "activeDeadlineSeconds": deadline, "automountServiceAccountToken": False,
        "terminationGracePeriodSeconds": 5, "nodeSelector": {"kubernetes.io/hostname": o["node"]}, "tolerations": tol, **spec}}
def holder(cname, space, name, deadline=300):
    res = {"requests": {"memory": o["request"], "cpu": "50m"}}
    if "limit" in o:
        res["limits"] = {"memory": o["limit"]}
    return pod(name, space, {"securityContext": user(1001), "containers": [{"name": cname, "image": PY,
        "command": ["python3", "-c", src("fill.py"), o["total"], o["n"], o["hold"]], "resources": res, "securityContext": safe}]}, deadline)
if kind == "base":
    r = {"memory": "64Mi", "cpu": "100m"}
    items = [ns("q1408-neighbour", "baseline"), ns("q1408-probe", "privileged"), {
        "apiVersion": "apps/v1", "kind": "DaemonSet", "metadata": {"name": "q1408-read", "namespace": "q1408-probe"},
        "spec": {"selector": {"matchLabels": {"app": "q1408-read"}}, "template": {"metadata": {"labels": {"app": "q1408-read"}}, "spec": {
            "automountServiceAccountToken": False, "securityContext": user(65534), "tolerations": tol,
            "terminationGracePeriodSeconds": 1, "nodeSelector": json.loads(o["pool"]),
            "containers": [{"name": "read", "image": PY, "command": ["python3", "-c", src("reader.py"), root, "14400"],
                "resources": {"requests": r, "limits": r}, "securityContext": safe,
                "volumeMounts": [{"name": "cgroup", "mountPath": "/h", "readOnly": True}]}],
            "volumes": [{"name": "cgroup", "hostPath": {"path": "/sys/fs/cgroup", "type": "Directory"}}]}}}}]
elif kind == "fill":
    items = [holder("fill", "q1408-neighbour", "q1408-fill")]
elif kind == "runner":  # rehearsal only: stands in for the CI job's worker
    items = [ns("q1408-tenant", "baseline"), holder("runner", "q1408-tenant", o["name"], 900)]
elif kind == "dind":
    run = ("until docker info >/dev/null 2>&1; do sleep 1; done; docker info --format 'driver {{.CgroupDriver}} v{{.CgroupVersion}}'; "
           f"docker pull -q {PY}; docker run --rm --cgroup-parent={root}/q1408 {PY} sh -c 'cat /proc/self/cgroup; exec python3 -c \"$0\" \"$@\"' \"$FILL\" {o['total']} {o['n']} {o['hold']}; echo exit $?")
    items = [pod("q1408-dind", "q1408-probe", {
        "initContainers": [{"name": "dind", "image": DIND, "restartPolicy": "Always", "args": ["dockerd", "--host=tcp://127.0.0.1:2375", "--tls=false"],
            "env": [{"name": "DOCKER_TLS_CERTDIR", "value": ""}], "securityContext": {"privileged": True},
            "resources": {"requests": {"memory": o["request"], "cpu": "50m"}, "limits": {"memory": o["limit"]}}}],
        "containers": [{"name": "job", "image": DIND, "command": ["sh", "-c", run],
            "env": [{"name": "DOCKER_HOST", "value": "tcp://127.0.0.1:2375"}, {"name": "FILL", "value": src("fill.py")}],
            "resources": {"requests": {"memory": "32Mi", "cpu": "50m"}, "limits": {"memory": "128Mi"}}}]})]
print(json.dumps({"apiVersion": "v1", "kind": "List", "items": items}, indent=1))
```

`.github/workflows/q1408-probe.yml`, pushed with `[q1408-probe] A1`, `A2` or `B` as the message:

```yaml
name: q1408-probe
on:
  push:
    branches: [claude/q1408-probe-run]
permissions: {}
jobs:
  hold:
    if: contains(github.event.head_commit.message, '[q1408-probe]')
    runs-on: gag-ci-scaleset
    timeout-minutes: 20
    steps:
      - if: github.run_attempt == 1
        env:
          MSG: ${{ github.event.head_commit.message }}
        run: |
          case "$MSG" in *' A2'*) mib=7372 ;; *) mib=5248 ;; esac
          echo "holding ${mib}Mi, limit $(cat /sys/fs/cgroup/memory.max)"
          { head -c "${mib}M" /dev/zero; sleep 900; } | tail > /dev/null
```
