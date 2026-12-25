# Release 2.2 Milestone Definition

> **Status: shipped as `v2.2.0` on 2026-12-25**, tagged at `5ca37a201` from the tree `v2.2.0-rc.2` validated at `f16c3aca9` ([gate run 51730122813](https://github.com/actions-gateway/github-actions-gateway/actions/runs/51730122813)); every gate in the [scope ledger](#scope-ledger) closed.
> The maintainer made recovery an operator can scope, switch off and follow the `v2.2.0` headline on 2026-12-06, and gated four rows of the November security audit's tail beside it the same day.

## Why this release exists

`v2.1.0` finishes automatic recovery's first half and says plainly where it stops.
Its runbook boundary names the limits an operator will meet: a disruption re-run takes the run's own failures with it (Q1434), a disruption in a worker's first seconds can re-run another job's run (Q1465), and a job past its `timeout-minutes` is re-run beside a memory kill (Q1399).
The audit behind Q1434 also found that `maxEvictionRetries: 0`, which the API reference calls the way to turn automatic re-runs off, neither stops the abandoned arm's force-cancel nor stays quiet: it pages the operator on every disruption.

The headline is **recovery an operator can scope, switch off, and follow**: re-run the disrupted job and nothing else, act on the job the runner actually held, honour the off switch, and say which run needs a person when recovery gives up.
That turns most of `v2.1.0`'s stated limits into closed ones, and adds no retry class.

The November security audit's open tail was the other candidate; four of its rows gate beside the headline, and [why those four and not the rest](#the-security-audits-tail-four-rows-gate) is below.

## What this release must NOT do

**It must not re-run a genuine failure, or widen what it re-runs.** `v2.1.0`'s boundary stands: every arm acts only on a cause GAG observes on facts it owns.
A change that narrows a re-run to the disrupted job is in scope; one that adds a class is not, unless its own dogfood reproduction lands first (R12 in [the recovery design](../q555-automatic-recovery-design.md)).

**It must not trade an alert for silence.** Fixing the `maxEvictionRetries: 0` alert storm cannot stop `ActionsGatewayEvictionRetriesExhausted` firing for a set whose budget is genuinely spent.

**It must not ship a blanket opt-in retry**, for the reason `v2.1.0` gave: `spec.flakyRetry` ([appendix G.17](../../design/appendix-g-future-enhancements.md#g17-opt-in-auto-retry-for-flaky-jobs-beyond-disruptions)) stays unscheduled.

## Scope ledger

What the `v2.2.0` tag waits for, per the [scope-ledger convention](../../development/maintaining-backlog.md#cutting-a-release-the-scope-ledger).
Sizes are the rows' own, and most of the mechanisms are read from source and not run, which each row says.

| Q-ID | Item | Gates? | Status |
|---|---|---|---|
| Q1429 | A disruption re-run takes the run's genuine failures with it | `2.2-gate` | ✅ landed: every disruption arm parks its re-run and re-runs the disrupted job alone beside a genuine failure |
| Q1398 | A disruption before its worker's start is judged against the wrong run | `2.2-gate` | ✅ landed: a disruption with no start recorded waits up to 5 minutes for it and is recovered on the run it names ([measured](#q1398-what-the-start-latency-measurement-found)) |
| Q1427 | `maxEvictionRetries: 0` reports every disruption as budget exhausted | `2.2-gate` | ✅ landed: a budget of 0 counts as `retries_disabled` on the withheld counter, and the exhausted counter keeps a spent budget |
| Q1428 | `maxEvictionRetries: 0` does not stop the abandoned force-cancel | `2.2-gate` | ✅ landed: at 0 the abandoned run is withheld as `retries_disabled` and not force-cancelled |
| Q1485 | Run probe E3: does a GAG force-cancel free the scale-set slot | `2.2-gate` | ✅ landed: it does, within a third of a second in two live runs ([measured](../q645-abandoned-completion.md#q1485--does-a-force-cancel-free-the-scale-set-slot-2026-12-22)) |
| Q1430 | An abandoned run's re-run wait is lost on an AGC restart | `2.2-gate` | ✅ landed: the wait is parked in the failure ledger, and its expiry is an Event |
| Q1230 | Never-started preemption and eviction victims re-run instead of cancel | `2.2-gate` | ✅ landed: scale-set victims with no container start take the abandoned arm; the classic half was unreachable |
| Q1255 | Make `increase()`-based alerts see a lazily created counter's first count | `2.2-gate` | ✅ landed: measured on promtool 3.17.0, six rules missed a new series' first count; promtool cases in `deploy/monitoring/tests/` now pin each one |
| Q1481 | A failed run or jobs read lets the abandoned force-cancel go ahead | rides | ✅ landed: a failed read withholds the cancel as `run_unread`, and the job stays queued at GitHub |
| Q1431 | `FlakyJobDetected` names a run with no repository | rides | ✅ landed: the Event names the run's `owner/repo`, and the completion log lines carry a `repository` field |
| Q1399 | Tell a kill's fail-fast siblings from a timed-out job | rides | ✅ landed: a cancel annotated as a timeout or a concurrency cancel is another failure; without `Checks: read`, the cancels are siblings as before |
| Q1404 | Recover two fail-fast matrices that each lost a leg behind a gate | rides | ✅ landed: the parked entry keeps the red dependents each release found; three slots, so the default budget of 2 ends in `EvictionRetriesExhausted` |
| Q1388 | An out-of-memory raise no node can hold spends the run's whole budget | rides | ✅ landed: an abandoned run waits for a worker at least as large, and an unplaced raise is a `RaisedMemoryUnplaced` Event naming `maxRequests.memory` |
| Q1468 | Count an out-of-memory kill whose reason wait expires | rides | ✅ landed: `actions_gateway_oom_reason_waits_total{outcome="expired"}`, and a log line naming the pod |
| Q1457 | Fail a reason the oom-reporter writes that the AGC does not know | rides | ✅ landed: `make oomreporter-reasons-check` compares the two sets |
| Q1459 | Name the oom-reporter's socket, interval and namespace flags alike | rides | ✅ landed: `-log-socket`, `-every` and `-report-namespace`, the old names kept as aliases until [Q1472](../../queue/Q1472.md) |
| Q1378 | Direct-egress gateway's workload policy opens GitHub to proxied workers | `2.2-gate` | ✅ landed: the GitHub rule moved to a policy selecting only workers not labelled `Proxied` |
| Q1437 | Unmeasured: deleting an EgressProxy may leave its projections behind | `2.2-gate` | ✅ landed: the envtest found both projections and the client key left behind; a deleted pool now withdraws them, including one deleted while the GMC was down |
| Q1373 | GMC may run a Deployment as any ServiceAccount in a tenant namespace | `2.2-gate` | ✅ landed: the guard admits only the AGC's own ServiceAccount or a tokenless pod, and the proxy pod no longer mounts a token |
| Q1483 | The GMC reaches tenant ServiceAccounts through the AGC's token | rides | ✅ landed: an AGC may create pods only as its gateway's worker ServiceAccount and, unless a meshed install opts out, with no projected token, may not change a pod's spec, and may not write a token Secret |
| Q1334 | Warn at admission when a gateway's GitHub host is not allowlisted | `2.2-gate` | ✅ landed: both webhooks warn by the reconciler's own verdict, never reject |
| - | RC validated on dogfood | gates | ✅ `v2.2.0-rc.1`, tagged 2026-12-22 at `ca9faf014`, passed all six legs on 2026-12-23 (run 51185623209); `v2.2.0-rc.2`, tagged 2026-12-25 at `f16c3aca9`, passed all six on 2026-12-25 (run 51730122813) |

## Pre-flight

Every verdict below was measured at `ca9faf014`, `main`'s tip after #2629 merged, on 2026-12-22, for `v2.2.0-rc.1`, except where a row names another commit.

| Check | Verdict |
|---|---|
| Version | `scripts/release/semver-floor.sh v2.1.0` at `401a7513c`: floor `MINOR`; 21 commits touch the released surface. The two commits after it, #2627 and #2629, touch none of it. |
| `main` green | `scripts/release/check-gates-green.sh`: 0 gates not green. `unit-test`, `license-notices` and `manifest-validate` ran on `ca9faf014`, and so did the scan the next row names. The other released-surface lanes ran in full on `401a7513c`, except `e2e-calico`, on `fcb7c9d7a`; `check-artifact-unchanged.sh` finds nothing on the released surface changed since the first, and its lane-scoped form nothing in the Calico lane's filter since the second. |
| Vulnerability policy | `scripts/release/check-vuln-policy.sh` passes on scan run 51181230359 of 2026-12-22 22:01 UTC. Eight CVEs in the Docker plugins of `build-runner` and `cache-runner` are excused until 2027-01-03, and the `worker`, `build-runner` and `cache-runner` images carry 44, 51 and 51 inherited findings. |
| Local gate | `make check` exit 0 on `ca9faf014`, with no failure line in its output. |
| Gating rows | No open row carries `2.2-gate`. |
| Gate premises | `scripts/release/semver-floor.sh v2.1.0` at `401a7513c` on 2026-12-22. No gating row is left open, so no row's reason can be falsified by the window. |
| API surface | `scripts/release/api-surface-since.sh v2.1.0` at `401a7513c`: no field, enum or default changed; three Event reasons, one metric, the reporter's flag aliases and five chart values are new. No rename was called for. |
| Chart READMEs | Every top-level key of the three `values.yaml` files is documented in its chart's README. |
| Notes | [Drafted](../../releases/v2.2.0.md) and interrogated: no defect in the product or the charts. The upgrade guide's command for meshed clusters used `--reuse-values`, which that page says not to use, and is corrected. |
| Operator caveats | `scripts/release/operator-caveats-since.sh v2.1.0`: each new section of `upgrade.md` was read into the notes. |
| Marketing | `features.md` said a disrupted job has its run re-run; it now says the job is re-run alone. `scripts/docs/check-comparison-stamps.sh --report`: 26 stamped verdicts, none unverified. |
| Roadmap | `make roadmap-check` passes. |
| Announce bar | The highlight names `v2.2.0`. |

**The candidate's dogfood run passed.** Run 51185623209 finished on 2026-12-23 at 10:23 UTC, and its evidence artifact names `ca9faf0147a8567f56350e7774e6c7e77f77f60b` and the legs kata, crd-smoke, soak, storage, dind and dragonfly.
Its three end-to-end runs, 51291674569, 51297640800 and 51301692842, ran on that commit and report no failed test.
The storage leg found every CRD already at `v2`, so it shows no migration.
Each Dragonfly network reading came back as expected, and the cluster was at rest when read on 2026-12-25 at 00:05 UTC.

**The oom-reporter's new default was checked apart from the gate.** Dogfood's oom-reporter is pinned to a released chart, so the gate does not exercise the `system-node-critical` default, and GKE refuses that class in a namespace without a quota for it.
On 2026-12-25 at 00:13 UTC, `ops.sh oom-reporter-install` upgraded dogfood from chart 2.1.0 to 2.2.0-rc.1 with one `default-pool` node up.
The agent pod ran both containers at `system-node-critical` (priority 2000001000) and began sampling, and the chart's quota counted it.
Chart 2.1.0 was then put back and the pool returned to zero.
Neither preemption on a full node nor GKE's refusal without the quota was tested.

### Re-read for `v2.2.0-rc.2`

The second candidate exists to carry dependency updates and the chart's upgrade check (#2636) into the release.
It was tagged at `f16c3aca9` on 2026-12-25 UTC, ten commits after `v2.2.0-rc.1`, and each verdict above was re-read over those ten.

| Check | Verdict at `f16c3aca9` |
|---|---|
| Version | `semver-floor.sh v2.1.0`: the floor is still `MINOR`. |
| `main` green | `check-gates-green.sh`: 0 gates not green, 2 skipped by path. Polaris ran at `d90963967`, and the chart has not changed since; the backlog lint ran in `make check`. |
| Vulnerability policy | `check-vuln-policy.sh` passes on scan run 51727240074 of 2026-12-25 04:49 UTC, with the same eight excused CVEs and the same 44, 51 and 51 inherited findings. |
| Local gate | `make check` exit 0, with no failure line in its output. |
| Gating rows | No open row carries `2.2-gate`. |
| API surface | One chart value is new, `admissionPolicy.agcWorkloadGuard.skipUpgradeCheck`. controller-gen v0.23.0 (#2632) adds limits to `evictionResponders` in the two template CRDs, which `api-surface-since.sh` does not report, because it reads no limit but an enum. |
| Chart READMEs | The new value has its row. |
| Artifacts | The Release has its 9 assets. `make verify-release` and `make verify-release-compat` pass, and the provenance of all eight images names `f16c3aca9`. |

**The new limits do not break a stored template.** Against a Kubernetes 1.35 API server, templates stored under `v2.1.0`'s CRD with 11 responders, a priority of 200000 or an empty name took a label edit and an image change after the new CRD was applied.
Creating the same three was refused.

**The second candidate's dogfood run passed.** Run 51730122813 finished on 2026-12-25 at 08:39 UTC, and its evidence artifact names `f16c3aca9ed8c6ad96d73dfd79accaf30770b0fe` and the same six legs.
Its three end-to-end runs, 51743070130, 51747133744 and 51751876877, each report 61 passed, 0 failed and 18 skipped.
The first ran the suite from `f16c3aca9` and the other two from `610c8dd9b`, because #2634 merged between them; that merge changed nothing on the released surface.
Every soak and network reading passed, and the storage leg again found every CRD already at `v2`.

### Re-read for the stable tag

Re-read on 2026-12-25 at `610c8dd9b`, `main` after #2634, for `v2.2.0` from `v2.2.0-rc.2`.

| Check | Verdict |
|---|---|
| Freeze | `check-artifact-unchanged.sh v2.2.0-rc.2 origin/main`: 8 files changed since the candidate, none on the released surface. |
| `main` green | `check-gates-green.sh`: 0 gates not green, 2 skipped by path; the rc.2 re-read above names what covers them. |
| API surface | `api-surface-since.sh v2.2.0-rc.2`: nothing changed. |
| Operator caveats | `operator-caveats-since.sh v2.2.0-rc.2`: one new section, the `evictionResponders` limits, which is in the notes. |
| Marketing | Nothing shipped since the candidate. `check-comparison-stamps.sh --report`: 26 stamped verdicts against ARC 0.15.1, still its newest release, and none unverified. |
| Roadmap | `make roadmap-check` passes. |
| Announce bar | The highlight names `v2.2.0`. |
| Vulnerability policy | `check-vuln-policy.sh origin/main` passes on scan run 51743312168 of 2026-12-25 06:56 UTC, with the same excused CVEs and inherited totals. |
| Stale wording | Three operator pages described `v2.1.0` as current or the oom-reporter as unreleased; they are corrected with the pin bump. |

### At the tag

`v2.2.0` was tagged on 2026-12-25 at `5ca37a201`, `main` after #2671, and published by run 51805526101.

| Check | Verdict |
|---|---|
| Freeze | `check-artifact-unchanged.sh v2.2.0-rc.2 origin/main`: 15 files changed since the candidate, none on the released surface. |
| Vulnerability policy | `check-vuln-policy.sh origin/main` passes on dispatched scan run 51767734103 of 2026-12-25 10:05 UTC, with the same excused CVEs and inherited totals. |
| Publish | The Release is not a draft or a prerelease, holds 9 assets, and is the one `/releases/latest` names. |
| Signatures | `make verify-release` and `make verify-release-compat` pass. |
| Provenance | All eight images' attestations name `publish.yml@refs/tags/v2.2.0` and source digest `5ca37a201`. |
| Image digests | `check-release-digests.sh v2.2.0` passes. Both charts, pulled from the registry, render with the digests the install pages now carry. |
| Published docs | `make verify-published-docs VERSION=v2.2.0` passes on the tag's own deploy. |

## Why the gating rows gate

### Q1429 and Q1398

These are the two limits `v2.1.0` states on the boundary (Q1434, Q1465), and closing them is the headline.
Q1429 is a change of shape rather than a flag: a job-scoped decision needs the run concluded, so the disruption arms park their re-run as the out-of-memory class does, where they used to call inside a 15-minute window.

### Q1398: what the start-latency measurement found

Read from dogfood's Cloud Logging on 2026-12-14, read-only, over the 30 days from 2026-11-18 to 2026-12-13.

- **No natural disruption happened.** Every `worker pod disrupted` line, 23 of them, was an out-of-memory probe or a worker removed before it ran; there was no eviction, preemption, node shutdown or drain, so the logs cannot show the defect firing.
- **A start still arrives for a killed runner.** All 8 runners killed for memory got a `scaleset: job started` line.
  One kill has a recorded time: its start was logged 18 seconds after it.
- **A start reaches the AGC 0 to 46 seconds after its job started** at GitHub: median 6, 90th percentile 36, over 41 jobs sampled.
- **The created-for job is often not the started one.** Of 132 scale-set starts, 64 took the job their worker was created for, 58 another job of the same run, and 10 a job of another run.
  The e2e set's 30 starts are left out, because its runner names do not carry the created-for job.

Q1429's release finds a job by its runner's name, which covers the same-run case once a re-run is parked on the right run; the other-run case, and a worker whose created-for job runs on another worker, needed the start.
A move of the parked re-run and its budget slot when the start arrived was the first design, and was not built: it refunds one run and charges another across two ledger writes, racing the first run's release.
The wait is 5 minutes, about six times the slowest start measured, leaving room for a listener reconnecting or a queue backlog the quiet month never produced, and under the 10 minutes a lost job takes to conclude, so it delays only the fallback for a start that never comes.
Waiting for the start charges one run once, and delays nothing, because the re-run is parked until its run concludes, and GitHub concluded a killed job about 10 minutes after it started ([measured](../q555-automatic-recovery-design.md#readings-from-the-binpack-turn-up-2026-11-24) on three kills).

### Q1427 and Q1428

The documented off switch does not switch recovery off, and the runbooks tell operators to use it: tenant onboarding's read-only `Actions` path and a workload that fails consistently.
An operator who follows them is paged on every disruption and still has runs force-cancelled.

### Q1430 and Q1230

Each leaves a run cancelled or re-run against the boundary, on an event the release cannot prevent: an AGC rescheduled during a starved pool, or a worker preempted while still `Pending`.

### Q1255

Q1427's fix is only checkable through the alert it calms, and the alert may already miss a set's first exhausted budget.
Measuring it is cheap, and its answer decides whether the alerts the headline relies on can be trusted.

### Q1378, Q1437, Q1373 and Q1334

Gated 2026-12-06, the audit rows that can be built without a design choice and leave no rename behind.
Q1378 misreports an isolation property, the security form of what the headline closes for recovery; Q1437 left a deleted pool's client private key in every consumer namespace; Q1373 is a route the Q1343 fix did not reach; and Q1334 is a warning rather than a stricter rule, so it ships in a minor.

## Explicitly out of scope

| Q-ID | Item | Why it is out |
|---|---|---|
| [Q1432](../../queue/Q1432.md) | Let a workflow or job opt out of the automatic re-run | Filed from an audit, with no request on record; Q1429 removes one case it protects against, a deploy that failed on its own being re-run beside a disrupted sibling, and leaves the deploy that was itself disrupted. |
| [Q1391](../../queue/Q1391.md) | A removed pull request's merge-group run is still re-run | Closing it needs a wider GitHub App permission than onboarding grants, and the row's open question is whether the saving is worth that; it costs one slot per disrupted job. |
| [Q1315](../../queue/Q1315.md), [Q1316](../../queue/Q1316.md) | The two retry classes `v2.1.0` punted | Unchanged from [`v2.1.0`'s reasons](../release-2.1.md#explicitly-out-of-scope): no discriminator separates either from a tenant's own failure. |
| [Q1408](../../queue/Q1408.md) | Re-run a job killed at the limit all pods share, with no tenant cause | Its reproduction is [partly run](../q1408-pods-limit-reproduction.md): the first reading did not rule it out, but the kill readings have not run on dogfood, and a build needs cluster-wide reads and a peak-memory reading that nothing has today. |

## The security audit's tail: four rows gate

The [November audit](../security-audit-2026-11.md)'s open rows were weighed as the headline.
Q1378, Q1437, Q1373 and Q1334 gate [for the reasons above](#q1378-q1437-q1373-and-q1334); the rest keep their place in the queue and ride if they land first:

- Q1378: a direct-egress gateway's workload policy opens GitHub to a proxied gateway's workers in the same namespace, while their status reads `Proxied`.
- [Q1379](../../queue/Q1379.md): a tenant can pre-claim scale-set names in an org it cannot reach; the fix is a design choice between two directions.
- [Q1384](../../queue/Q1384.md): make projection names injective; the cost is renaming objects operators may already see.
- [Q1344](../../queue/Q1344.md): drain-then-delete for a renamed set, or the documented residual; an open choice.
- Q1373 and Q1437: a GMC Deployment's ServiceAccount, and the projections an EgressProxy delete left behind (both have landed).
- Q1334, [Q1350](../../queue/Q1350.md), [Q1396](../../queue/Q1396.md): an admission warning for an unlisted GHES host, narrower FQDN blob egress, and the `privileged-dind` memory limit that does not bound a job's containers.

Every confirmed finding is low severity.
Q1379 and Q1344 cannot be built until their design choice is made, Q1384's fix renames objects operators may see, and Q1350 and Q1396 start with a measurement, so none of them gates.

## The oom-reporter riders

Q1457, Q1459 and Q1468 joined the ledger as riders on 2026-12-13.
Q1459's flag renames ship here if they land: each release that ships the reporter without them is one more release whose spellings the aliases have to cover, and only the chart passes those flags.
Q1468 is the "follow" half of the headline for the out-of-memory class: an expired reason wait reads today exactly like a gateway with no reporter.

## Release-note items with no upgrade note

These need no migration note, so the [upgrade guide](../../operations/upgrade.md#migration-notes) does not carry them, and the curated notes have to name them:

- **Excused findings in `build-runner` and `cache-runner`.** Eight HIGH CVEs in the `docker-buildx` and `docker-compose` plugins have no Docker release carrying their fix, and CI excuses them until 2027-01-03 ([the entries](../../../scripts/security/trivyignore-docker-tools.yaml)).
  Re-read that file when the notes are drafted: after that date the scan blocks again, and with it every pull request that triggers it.
- **Go 1.27.5 and `golang.org/x/net` v0.65.0** in the gateway's own binaries, which clears GO-2026-7038, GO-2026-7051 and GO-2026-7052.
