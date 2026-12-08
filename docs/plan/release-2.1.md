# Release 2.1 Milestone Definition

> **Status: scoped 2026-11-09; the [scope ledger](#scope-ledger) says what has landed and what still gates the tag.** The maintainer made flaky-job detection and automatic retry for more platform failures the `v2.1.0` headline on 2026-11-09.
> A row added since then gates for the reason [under its ID](#why-the-rows-added-since-gate).
> Nothing here is a commitment to a date.

## Why this release exists

`v2.0.0` ships the first half of automatic recovery: flaky-job detection (Q555), the futility checks on the disruption arms (Q1181), and the first retry class, an out-of-memory kill under right-sizing (Q1183).
Each of those landed ahead of the dogfood readings its design put first, and the classes after the first are designed but not built ([q555-automatic-recovery-design.md](q555-automatic-recovery-design.md)).
This release finishes it: it measures what the shipped half rests on, and was to add a class where something GAG owns separates it from a tenant's own failure, so that fewer platform failures need someone to click re-run.
Neither of the two classes it named is buildable on what has been read, each for the reason [below](#explicitly-out-of-scope), so both are punted and it ships no new retry class.
What it ships is [in the ledger](#scope-ledger), among it job-granular re-run (Q1319), the fix that keeps the out-of-memory class off a job whose pod has not named it (Q1389), the detection readings and their corrections, and the reporter that says which memory limit ran out (Q1403).

The order inside the release is the design's: the measurements first, because each class and the job-granular re-run are built on their answers.

## What this release must NOT do

**It must not re-run a genuine failure.** The boundary in [troubleshooting.md](../operations/troubleshooting.md#which-disruptions-auto-re-run-a-job-and-which-never-do) stands: every class retries only a cause GAG can observe on facts it owns (R9), arrives with a dogfood reproduction (R12), and is punted rather than shipped when no discriminator separates it from a tenant-caused shape.
Two known limits stay from `v2.0.0`.
Beside a memory kill, a job past its `timeout-minutes` is re-run with it where no job ended `failure` on its own, because GitHub's job list spells it as it does a fail-fast sibling ([how](../design/04-operational-flows.md#the-re-run-takes-only-the-killed-jobs-q1319), Q1399).
Beside any other disruption, a job that failed on its own is re-run with the disrupted one, because those arms call `rerun-failed-jobs` and only the out-of-memory class re-runs the killed job alone; the boundary says so since Q1434, and the fix is [Q1429](../queue/Q1429.md).

**It must not ship a blanket opt-in retry.** `spec.flakyRetry` from [appendix G.17](../design/appendix-g-future-enhancements.md#g17-opt-in-auto-retry-for-flaky-jobs-beyond-disruptions) stays unscheduled; the direction is classified platform failures on the existing arms.

## Scope ledger

What the `v2.1.0` tag waits for, per the [scope-ledger convention](../development/maintaining-backlog.md#cutting-a-release-the-scope-ledger).

| Q-ID | Item | Gates? | Status |
|---|---|---|---|
| Q1236 | Measure flaky-job detection on dogfood: result spelling, re-run job IDs (M1, M2, M4) | `2.1-gate` | ✅ measured 2026-11-22; three refuted assumptions filed as Q1374 to Q1376 |
| Q1376 | Record a failed job's context from its terminated pod, not the still-`Running` one (M4) | `2.1-gate` | ✅ landed: the record is amended when the worker finishes |
| Q1375 | Keep jobs that share one `name:` from pairing as a false flake (M2) | `2.1-gate` | ✅ landed: the run's job list tells a re-run from a job of the same name |
| Q1374 | Record a job killed by `timeout-minutes`, which `JobCompleted` reports `canceled` (M1) | `2.1-gate` | ✅ landed: counted once its re-run passes and GitHub's annotation says it exceeded its limit; tested against a fake only |
| Q1317 | Reproduce the out-of-memory retry class on dogfood (M3, R12) | `2.1-gate` | ✅ reproduced 2026-11-22 under `Throughput`: the kill takes the runner, and the class fires and re-runs as built; `Binpack` is Q1382's |
| Q1382 | Reproduce the out-of-memory retry class on a `Binpack` set (R12) | `2.1-gate` | ✅ reproduced 2026-11-24: the request rises with the limit and the re-run succeeds; a raise no node can hold is filed as Q1388 |
| Q1389 | Keep the out-of-memory class from acting before the pod names the job it ran | `2.1-gate` | ✅ landed: the class waits up to 15 minutes for the job's start, and gives up with no raise and no re-run |
| Q1320 | Build the `already_rerun`, `run_succeeded` and `worker_unstartable` checks | `2.1-gate` | ✅ landed on the scale-set tier; `worker_unstartable` reads the startup verdict only, not placeability |
| Q1318 | Measure the `superseded` check on a fork PR whose branch is `main` (M5) | `2.1-gate` | ✅ measured 2026-11-22 from the API: the `event` filter separates a fork's `main` from upstream's; a displaced merge-group run is not cancelled, filed as Q1381 |
| Q1381 | Withhold the re-run of a merge-group run displaced from the queue, which GitHub does not cancel | `2.1-gate` | ✅ landed: withheld once the pull request has a newer group, which 5 of 106 measured had as they concluded (the failed ones among 373 runs that never merged); a removed one not queued again is [Q1391](../queue/Q1391.md), not gated |
| Q1319 | Re-run only the classified job, found by its runner's name | `2.1-gate` | ✅ landed: M6 measured 2026-11-24, and the out-of-memory retry re-runs the killed job alone |
| Q1401 | Recover a fail-fast matrix's siblings behind an aggregate job | `2.1-gate` | ✅ landed for one matrix and one aggregate, on a second attempt and a second slot of `maxEvictionRetries`; what is left is in the upgrade notes |
| [Q1315](../queue/Q1315.md) | Retry a job failed while its colocated egress proxy pool was unavailable | rides | ⤴ punted: [explicitly out of scope](#explicitly-out-of-scope) |
| [Q1316](../queue/Q1316.md) | Retry a job whose Docker-in-Docker sidecar crashed under it | rides | ⤴ punted: [explicitly out of scope](#explicitly-out-of-scope) |
| Q1395 | Keep a nested container's out-of-memory kill from reading as a platform fault on the sidecar | `2.1-gate` | ✅ landed: a sidecar's `OOMKilled` is a fault only with exit code 137; the status it is keyed on was read under Kata on 2026-11-25, `OOMKilled`, 143, after each of two nested kills, and the rule is unit-tested and not run on a cluster |
| Q1400 | Keep a runner killed for its node's memory from being read as killed at its own limit | `2.1-gate` | ✅ landed as text: the Events name the worker, its node, its memory request and its limit, and no cause; nothing the AGC reads separates the two ([what each fact says](../design/04-operational-flows.md#out-of-memory-under-right-sizing-the-first-retry-class-scale-set-q1183)) |
| Q1403 | Say which memory limit killed a container, with a node reporter | `2.1-gate` | ✅ landed: [a node reporter](q1403-oom-kill-reporter.md) writes the limit as a condition and an Event, and the failed job's record names it; CI's kind lane holds one kill at each of four limits to both, and the operator's page states what GKE has not shown; not whose memory it was |
| Q1406 | Act on the limit a killed runner's condition names | rides | ✅ landed, on under the reporter's guard: `oomRetryPolicy` defaults to `Auto`, which the GMC resolves to `UseReportedLimit` where the reporter chart's condition guard covers the namespace (#2542); under it a kill waits up to 30 s for its reason, and one above the runner's limit is withheld as `above_container`; unit- and envtest-tested, with no e2e, and run on GKE dogfood on 2026-12-07 (Q1436) |
| Q1407 | Read the kernel log beside the counters, as a reporter option | rides | ✅ landed, off by default: a uid-0 `SYSLOG` container hands the agent each kill's line as numbers, and the controller writes the line's limit as a `Log` reason where the counters name none, which the gateway does not act on; CI's kind lane holds four kills' lines, a forged line's refusal and a missed kill's `LogContainerLimit`; run on GKE dogfood on 2026-12-07, unrefused (Q1436) |
| Q1434 | Say that a disruption re-run takes the run's own failures with it | `2.1-gate` | ✅ landed: the runbook's boundary, the README and the comparison page name the limit; re-running the disrupted job alone is [Q1429](../queue/Q1429.md), not gated |
| Q1436 | Run the out-of-memory `UseReportedLimit` setting and the kernel-log option on dogfood | `2.1-gate` | ✅ read on `v2.1.0-rc.1`, 2026-12-07: `Auto` resolved to `UseReportedLimit` under the chart; kills at a runner's own limit were raised and re-run with Events naming the limit, and one at the pods' limit was withheld as `above_container`, the counter rising once; conditions came 0 to 6 s after the kill against the 30 s wait. The kernel log was read on every GKE node, and a kill with no agent read `LogContainerLimit` |
| Q1394 | Re-run one job whose runner was killed, on dogfood | `2.1-gate` | ✅ read on `v2.1.0-rc.1`, 2026-12-07: GitHub accepted the single-job call for each of two killed jobs in turn, the failed sibling kept its first attempt and the run stayed `failure`; a killed job a later attempt did not re-run kept its runner's name |
| Q1462 | Let an old oom-reporter controller skip a line of a level it lacks | `2.1-gate` | ✅ landed: the controller skips and logs a kernel-log line of a level past the last it knows, and reads the report's kills and other lines; unit-tested, and the rollout order it guards against is not measured |
| Q1465 | Say that a disruption before a worker's start can re-run another run | `2.1-gate` | ✅ landed: the runbook's boundary names the limit, read from source on 2026-12-07 and not run; the fix is [Q1398](../queue/Q1398.md), not gated |
| Q1467 | verify-release fails every image under cosign v3.1.6's bundle default | `2.1-gate` | ✅ landed (#2555): `make verify-release` reads the images' v2 signatures with `--new-bundle-format=false`, and `v2.1.0-rc.1` verifies all 29 checks on cosign v3.1.6 and on v2.5.2, measured 2026-12-07; under v3.1.4 it had been verifying the build-provenance attestation instead |
| - | RC validated on dogfood | gates | ✅ `v2.1.0-rc.1` at `c2bb2ac10`, 2026-12-07: run 47847776549 passed all six legs; Q1436's and Q1394's readings, not among them, were taken on the same candidate the same day |

**Scoped 2026-11-09.
Q1406 and Q1407 ride; the `rides` cells on Q1315 and Q1316 mark punted rows.** `v2.1.0` follows `v2.0.0`, so nothing here waits on anything but its own row and the 2.0 tag.
The ledger takes a row for each item that merges onto the released surface before the tag.

## Pre-flight

Every verdict below was measured at `8df621557`, `main`'s tip after #2551 merged, on 2026-12-07, for `v2.1.0-rc.1`, except where a row names an earlier reading.

| Check | Verdict |
|---|---|
| Version | `scripts/release/semver-floor.sh v2.0.1`: floor `MINOR`; 32 `feat` and `fix` commits ship, 14 of them `feat`, the reporter, `oomRetryPolicy` and the recovery checks among them, plus two dependency bumps with no semver weight. |
| `main` green | `scripts/release/check-gates-green.sh`: 0 gates not green, 4 path-skipped. `e2e-test`, `unit-test` and `security-scan` were dispatched on `8df621557` and passed; `integration-test` ran in full on `ef488f9f8` (#2552), and `check-artifact-unchanged.sh` finds nothing on the released surface changed since; `e2e-calico`, `license-notices` and `manifest-validate` ran in full on `f4cba269f`, and the lane-scoped check finds no change since in their filters. |
| Vulnerability policy | `scripts/release/check-vuln-policy.sh` passes, on dispatched scan run 47786585614 of 2026-12-07 09:06 UTC; two CVEs in `build-runner`'s Docker binaries are excused until 2026-12-17, and the runner images carry 79, 77 and 77 inherited findings. |
| Local gate | `make check` exit 0 on a branch at `8df621557`, with no failure line in its output. |
| Gating rows | Q1436 and Q1394 were read on this candidate on 2026-12-07 and confirmed what each asserted. Q1462 (#2552), Q1465 (#2551) and Q1467 (#2555) landed. |
| Gate premises | `scripts/release/semver-floor.sh v2.0.1` at `7509d2c42` on 2026-12-07: 31 commits ship and two dependency bumps ship with no semver weight. Each open row's reason, and this plan's, read against that list. Q1436 holds as #2545 and #2550 restate it: #2542 resolves `Auto` to `UseReportedLimit` under the reporter's guard, no e2e under `test/` or `cmd/*/test` sets `oomRetryPolicy`, and the kernel-log read has run on kind alone. Q1394 holds: `job_rerun.go` still re-runs a killed job alone, and no commit in the window read that call on GitHub. Q1462 holds: `v2.0.1` ships no `cmd/oomreporter`, so the levels arrive with this release, and #2552's session confirmed the whole-report refusal at `e5ca76e03`. Q1465 holds as read from source: #2551's session read Q1398's three claims at `e5ca76e03` and ran none; `JobStarted` is handled, which narrows the window to before that message arrives and leaves the limit. No reason changed a row's weight. Re-read at `8df621557`: the two commits since are #2552 and #2551, which close Q1462 and Q1465 and touch neither remaining row's reason. |
| API surface | `scripts/release/api-surface-since.sh v2.0.1` plus a review by hand against [api-review.md](../development/api-review.md), since the script does not scan `cmd/oomreporter` or list metric label values (Q1458). Two names are renamed before the cut: `WorkerPodRunnerIdle` to `WorkerPodIdleRunner` (#2539), and the field `oomKillReasons: Record | Act` to `oomRetryPolicy: Auto | AssumeContainerLimit | UseReportedLimit` (#2542), named for the retry it governs, with an `Auto` default the GMC resolves by the reporter chart's condition guard. `PodsLimit` keeps its name, and a rename to `NodePodsLimit` was withdrawn because it named the wrong rung. #2540 instead adds `SliceLimit` and `NodeLimit`, renames `AbovePods` to `AbovePodsLimit` so every limit ends in `Limit`, and stops the reporter's pages asserting a node-wide kill nobody has reproduced. Deferred: a test tying the reporter's reasons to the AGC's copy (Q1457) and the reporter's flag names (Q1459). #2552, after this reading, adds one controller log line and no field, reason, Event or metric. |
| Chart READMEs | `make chart-values-docs-check` passes, and every documented default was read against `values.yaml` by hand; the oom-reporter README's node-wide claim is #2540's hedge. |
| Notes | [Drafted](../releases/v2.1.0.md) and interrogated: Q1119's shipped change is a refactor and left the fixes, and the CRD step was corrected to the release asset the upgrade page applies. |

### Re-read for the stable tag

Re-read on 2026-12-07 at `ae80191f9`, `main` after #2559, for `v2.1.0` from `v2.1.0-rc.1`.

| Check | Verdict |
|---|---|
| Freeze | `scripts/release/check-artifact-unchanged.sh c2bb2ac10 origin/main`: 13 files changed since the candidate, none on the released surface. |
| API surface | `scripts/release/api-surface-since.sh 8df621557`: nothing changed. |
| Operator caveats | `scripts/release/operator-caveats-since.sh 8df621557` watches `upgrade.md` and `troubleshooting.md` and finds neither changed. Read by hand, the other operator pages changed are `oom-reporter.md` (#2558, the GKE readings, in the notes' **The oom-reporter on GKE**) and `security-operations.md` (#2555), whose `--new-bundle-format=false` on a hand-run cosign v3 verify is now in the notes' **Verifying this release**. |
| Marketing | Nothing shipped since the candidate belongs on a curated surface. `features.md` called the gateway's handling of the reporter opt-in, which #2542 made the default where the chart guards the namespace, and did not say the out-of-memory retry re-runs the killed job alone; the README called the reporter imageless. All three corrected before the tag. `scripts/docs/check-comparison-stamps.sh --report`: 26 stamped verdicts, none unverified. |
| Roadmap | `make roadmap-check` passes; the roadmap's Q1408 and Q1429 entries describe what 2.1 shipped as shipped and what remains as next. |
| Announce bar | The highlight names `v2.1.0`: the reporter and the killed job re-run alone. |
| Vulnerability policy | `scripts/release/check-vuln-policy.sh origin/main` passes on dispatched scan run 47961068888 of 2026-12-08 01:15 UTC: the same two excused CVEs until 2026-12-17, and 79, 77 and 77 inherited findings, unchanged from the candidate's scan. |
| Validation | The notes name `v2.1.0-rc.1` at `c2bb2ac10`, run 47847776549, and the Q1436 and Q1394 readings. |

### At the tag

`v2.1.0` was tagged on 2026-12-08 at `693ef8ae5`, `main` after #2560, and published by run 47981647729.

| Check | Verdict |
|---|---|
| Freeze | `scripts/release/check-artifact-unchanged.sh c2bb2ac10 origin/main`: 21 files changed since the candidate, none on the released surface. |
| Vulnerability policy | `scripts/release/check-vuln-policy.sh origin/main` passes on dispatched scan run 47980500532 of 2026-12-08 03:39 UTC, with the same excused CVEs and inherited totals as the re-read above. |
| Publish | The Release is not a draft or a prerelease, holds 9 assets, and is the one `/releases/latest` names. |
| Signatures | `make verify-release VERSION=v2.1.0` verifies every image, all three charts and both blob bundles. |
| Provenance | The `gmc` image's attestation names `publish.yml@refs/tags/v2.1.0` and source digest `693ef8ae5`. |

## Why the rows added since gate

One heading per row or set, in ID order.

### Q1374 to Q1376

Gated from 2026-11-22.
They are the readings' three refutations, and each broke a premise the rest builds on: Q1376 the context Q1315 and Q1316 recognise their classes from, and Q1374 and Q1375 the `trigger="other"` rate this release measures success by, biased in opposite directions.

### Q1381

Settled 2026-11-22.
Its re-runs landed in merge-queue runs nothing reads, and each spent a `maxEvictionRetries` slot, which is the opposite of what this release is for.
The case it leaves is [Q1391](../queue/Q1391.md).

### Q1389

The out-of-memory class `v2.0.0` shipped could act on the wrong job where a worker died before its pod named the job it ran, reproduced in a unit-test probe and fixed on 2026-11-24.

### Q1394

Gated 2026-12-06.
Job-granular re-run (Q1319) rests on GitHub accepting the single-job call for a job whose runner was killed, and no reading has made that call; a refusal would spend the retry's slot and land nothing.
It is read on the candidate's dogfood validation, beside Q1436.

### Q1395

Settled 2026-11-24.
Detection could name a platform fault that did not happen, in the release whose headline is telling platform failures from a job's own.

### Q1400

Settled 2026-11-24.
The out-of-memory class `v2.0.0` shipped could name a cause it did not check, in the release whose headline is telling platform failures from a job's own: its Events named the runner's own limit for a kill the node could have made.
They name no cause now, and what the class re-runs, raises and withholds is unchanged; a kill at `kubepods`' limit leaves the same status, reproduced on GKE on 2026-11-25, and a node-wide kill has not been reproduced.

### Q1401

Job-granular re-run (Q1319) recovered less than `v2.0.0` on a fail-fast matrix behind an aggregate job, and recovering less is the opposite of what this release is for.
What it still recovers less of is [in the upgrade notes](../operations/upgrade.md#non-breaking-an-out-of-memory-retry-re-runs-the-killed-job-not-every-failed-job-of-its-run).

### Q1403

Naming no cause leaves the operator without one, and [its design](q1403-oom-kill-reporter.md) reads which limit ran out on the node.

### Q1434

Gated 2026-11-27.
The boundary this release must not cross was stated as holding with one limit, and an audit read a second from source: every disruption arm but the out-of-memory class re-runs each failed job of the run, a job's own failure among them.
The behaviour is older than `v2.0.0` and this release does not change it; what gated is the statement, in the release whose headline is telling platform failures from a job's own.

### Q1436

Gated 2026-11-28.
Q1406 and Q1407 landed with neither path run on a real node: the `UseReportedLimit` setting has no e2e, and the kernel-log option's read has run on kind alone.
Each changes or reports what the gateway does after an out-of-memory kill, in the release whose headline is telling platform failures from a job's own.
Since #2542 the first is no longer opt-in: `oomRetryPolicy` defaults to `Auto`, which resolves to `UseReportedLimit` wherever the reporter covers the namespace, so a refuted reading would ship a default.

### Q1462

Gated 2026-12-06.
The reporter's report format arrives with this release, and the controller it ships is the one that will read a later release's agents while the two roll.
A skip for an unknown level is only useful in that controller, so it lands here or the first upgrade that adds a level loses kills.

### Q1465

Gated 2026-12-06, for Q1434's reason: a disruption in a worker's first seconds can re-run another job's run ([Q1398](../queue/Q1398.md)), and the boundary the operator reads does not say so.
The fix stays Q1398's and does not gate.

### Q1467

Gated 2026-12-07.
The notes tell an operator to run `make verify-release`, and on the pinned cosign v3.1.6 it fails every image of every release, so the release's own verification step is red until the verifier names the format the images are signed in.

## Explicitly out of scope

| Q-ID | Item | Why it is out |
|---|---|---|
| [Q1315](../queue/Q1315.md) | Retry a job failed while its colocated egress proxy pool was unavailable | Nothing read so far tells a job the outage failed from one that failed for its own reason during it (reasoned), so the class could re-run genuine failures, which this release must not do. The designed reading also misses an outage the worker outlives and that is over when the completion arrives ([the readings](q555-automatic-recovery-design.md#readings-for-the-egress-proxy-class-q1315), 2026-11-24, kind), and how often a pool loses every replica is unmeasured. The row keeps its place in the queue. |
| [Q1316](../queue/Q1316.md) | Retry a job whose Docker-in-Docker sidecar crashed under it | A class needs a platform cause that kills the sidecar and leaves the runner alive to fail the job, and none was found: [the second of two dogfood runs](q1316-dogfood-reproduction.md#what-the-second-run-settles), on 2026-11-25, filled a node to `kubepods`' limit and killed the runner, in four kills of four, and a class without it would retry jobs that failed for their own reason, which this release must not do. A node-wide kill's order is computed and not read, and how often a sidecar crashes first is unmeasured. The row is deferred, with the trigger that would revive it. |
