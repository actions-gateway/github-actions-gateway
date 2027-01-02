# Release 2.3 Milestone Definition

> **Status: scoped 2026-12-26; the [scope ledger](#scope-ledger) says what has landed and what still gates the tag.** The theme is bugs and security.
> This is intent, and it sets no date.

## Why this release exists

`scripts/release/semver-floor.sh v2.2.0` read `FLOOR: MINOR` on 2026-12-26: 11 commits since the tag touch the released surface, and #2654 adds a feature to it.
So the next release from `main` is a minor whatever else lands, and most of what is waiting to ship is fixes.

Two changes give an operator a reason to upgrade beyond those fixes:

- **The published chart carries its own image digests.** Today an operator copies four digests from the docs into the install command, and a version bump that misses them installs the new chart with the previous release's images.
- **The Actions Gateway Controller (AGC) retires a scale set nobody serves any more.** Today a renamed or deleted `RunnerSet` leaves its scale set at GitHub, and the next tenant to claim the name receives the jobs still queued on it.

Three hardened worker templates are named beside them.
[The candidate waits](#what-the-candidate-waits-for) until each has landed or moved to a later release, and a negative reading never holds the tag, for [the reason below](#q1369-and-q1370-ride).

## What this release must NOT do

**It must not break an upgrade.** A minor removes no field, value or exported Go name, so what Q1439 deprecates here stays until `v3.0.0`.

**It must not let an unpinned image render.** Baking digests into the published chart leaves [render-time enforcement](../design/05-security.md#first-party-digests-are-enforced-at-chart-render-time) as it is: a chart rendered from a checkout still fails while any of the four is empty.

**It must not ship a template nothing runs.** The [library's membership rule](../../deploy/templates/README.md#what-may-ship-here) holds for all three new entries: each needs a dogfood job that runs on every candidate.

## Scope ledger

What the `v2.3.0` tag waits for, per the [scope-ledger convention](../development/maintaining-backlog.md#cutting-a-release-the-scope-ledger).
The ledger takes a row for each other item that merges onto the released surface before the tag.

| Q-ID | Item | Gates? | Status |
|---|---|---|---|
| Q1354 | Bake the image digests into the published charts | `2.3-gate` | ✅ landed (#2738) |
| [Q1547](../queue/Q1547.md) | Delete the image digests from the install commands, in the pin bump | `2.3-gate` | 🔲 open; waits for the bump |
| Q1344 | Drain, then delete, the scale set a rename or a delete leaves behind | `2.3-gate` | ✅ landed (#2745, #2750, #2751, #2773, #2774) |
| [Q1562](../queue/Q1562.md) | Rename a runner set in the candidate gate | `2.3-gate` | 🔲 open; the leg is in the gate and waits for its first run against a candidate |
| Q1369 | Ship a CI-validated `kata-plain` template | rides | ✅ landed; its first job on dogfood runs with the candidate |
| Q1370 | Ship a CI-validated rootless BuildKit template | rides | ✅ landed; it needs two profiles on the nodes, and its dogfood job first runs on the next candidate |
| Q1564 | Ship a rootless Docker template for jobs that need Docker without Kata | rides | ✅ landed; its dogfood jobs first run on the next candidate |
| Q1566 | Run `container:` jobs on the two existing Docker templates | rides | ✅ landed; its dogfood jobs first run on the next candidate |
| Q1134 | Keep GitHub's `latest` on the highest stable version | rides | ✅ landed (#2733) |
| Q1439 | Deprecate the four condition reasons nothing sets | rides | ✅ landed (#2737) |
| [Q1493](../queue/Q1493.md) | Take deleted backlog IDs out of the operator docs | rides | 🔲 open |
| Q1424 | Hold a sizing profile's requests to the template's pod-level resources | rides | ✅ landed (#2683) |
| Q1479 | Honour `maxEvictionRetries: 0` while a set's references do not resolve | rides | ✅ landed (#2682) |
| Q1520 | Keep the PriorityClass allowlist current while a terminating GMC pod serves | rides | ✅ landed (#2685) |
| Q1350 | Admit only GitHub's published storage accounts in FQDN mode | rides | ✅ landed (#2686) |
| Q1502 | Stop handing out a token in the last 30 seconds before it expires | rides | ✅ landed (#2692) |
| Q1500 | Stop one hung ledger call stalling every set's recovery | rides | ✅ landed (#2703) |
| [Q1530](../queue/Q1530.md) | Read a parked re-run again before a sweep acts on it | rides | ✅ landed (#2715); watched as a flake |
| Q1346 | Keep the shipped cache and mirror Deployments off worker nodes | rides | ✅ landed (#2695) |
| Q1423 | Cut an Event note the API server would refuse | rides | ✅ landed (#2698) |
| Q1470 | Drop the removed allowlist ConfigMap from rejection remedies | rides | ✅ landed (#2699) |
| Q1294 | Stop granting the AGC Secret `list` and `update` | rides | ✅ landed (#2700) |
| Q1384 | Give every shared egress proxy its own projection name | rides | ✅ landed (#2707) |
| Q1509 | Warn when an `EgressProxy`'s CPU target is below what an autoscaler accepts | rides | ✅ landed (#2696) |
| Q1494 | Report no expiry for an abandoned wait already re-run | rides | ✅ landed (#2704) |
| Q1478 | Re-run the jobs GAG force-cancelled beside a failed job | rides | ✅ landed (#2728) |
| Q1488 | Read a never-started worker's run again after a failed read | rides | ✅ landed (#2731) |
| Q1477 | Count a counter reset between the alert window and an hour | rides | ✅ landed (#2690) |
| Q1471 | Show a counter's first increment on the dashboards | rides | ✅ landed (#2694) |
| Q1345 | Pin controllers, proxies and workers to separate pools in the policy samples | rides | ✅ landed (#2708) |
| Q1554 | Judge the image set on the `runner` container in `RunnerVersionTooOld` | rides | ✅ landed (#2780) |
| Q1544 | Log AGC Secret deletes in the sample audit policy | rides | ✅ landed (#2782) |
| Q1529 | Repeat a refused record of a job re-run on its own | rides | ✅ landed (#2783) |
| Q1553 | Keep a working `EgressProxy` off `Degraded` on Calico 3.29 to 3.31 | rides | ✅ landed (#2784) |
| Q1551 | Read the assigned job count where GitHub sends it | rides | ✅ landed (#2785) |
| [Q1557](../queue/Q1557.md) | Hold `maxWorkers` across a renamed set's two listeners | rides | ✅ landed (#2787); watched as a flake |
| - | RC validated on dogfood | gates | 🔲 no candidate cut; the [items](#what-the-candidate-waits-for) it waited for have landed |

## Why the gating rows gate

### Q1354

The failure it removes is silent: the chart checks that a digest is set, and not that it belongs to the chart's version.
`publish.yml` hands each image leg's own digest to `chart-publish`, which writes the four into the chart before signing it, and the oom-reporter's one into its chart.
Another digest beside the chart's own repository draws a warning in Helm's output and is not refused, since refusing would stop upgrades that replay stored digests and installs that run a custom image or hold one back.
The first upgrade is the part to get right: the documented `--reset-then-reuse-values` replays an operator's stored digests over the baked ones, which is the same silent mismatch, so [the upgrade note](../operations/upgrade.md#action-required-if-your-helm-release-stores-image-digests-clear-them-once) clears them.

### Q1344

It closes an open residual in [the threat model](../design/05-security.md#cross-tenant-job-acquisition-via-a-shared-scale-set-name) that depended on an operator remembering a manual step.
GitHub's half is [measured](q1344-scaleset-delete.md#the-readings-2026-11-22): it accepts the delete, and a queued job survives it, so only draining protects the queue.
What was left was GAG's own [design](q1344-scaleset-retirement.md), which made this the row most likely to hold the tag.

## What the candidate waits for

No candidate is cut until Q1489, Q1554 and Q1557 have landed, and Q1369, Q1370, Q1564 and Q1566 have each landed or been moved to a later release.
Q1489 (#2777), Q1554 (#2780), Q1557 (#2787), Q1369 (#2786), Q1370 (#2792), Q1564 (#2802) and Q1566 have landed.
Nothing in this section holds the candidate any more.

- **Q1554:** its fix changes the Actions Gateway Controller, so a candidate cut before it would not carry it and would have to be cut again.
- **Q1489:** its fix moves the dogfood e2e runner images to `actions/runner` 2.339.1.
  A candidate is validated by running jobs on those runners, and GitHub stops sending jobs to a runner version it has retired, so the move comes first.
- **Q1557:** a test of the scale-set retirement that Q1344 added failed about one run in 24, with a renamed set assigned more jobs than its `maxWorkers`.
  Its fix changes the Actions Gateway Controller, so a candidate cut before it would not carry it and would have to be cut again.
- **Q1369 and Q1370:** both templates were started on 2027-01-01, and the candidate waits so they ship in `v2.3.0` if their readings allow it.
  [The rule below](#q1369-and-q1370-ride) still decides a negative reading: that template moves to a later release, and stops holding the candidate.
- **Q1564 and Q1566:** both change the shipped worker templates and add a job to the candidate gate, so the candidate has to carry them for that job to run on it.
  Neither has run on GKE.
  If one of them fails there and the fix is not small, it moves to a later release.

None of these is a `2.3-gate` row: they hold the candidate, and the tag follows from the candidate's verdict.
The candidate pre-flight reads `2.3-gate` labels and does not read this section, so whoever cuts the candidate checks each one.

## The candidate gate gains a rename

Q1344's tests run against a fake GitHub, and no end-to-end spec renames a runner set or waits for a drain.
Q1562 adds a leg to the candidate gate that renames an idle set, waits for the old scale set to be retired, confirms at GitHub that it is gone, and renames the set back.

The candidate's validation waits for that leg.
It changes the gate's scripts and nothing the release ships, so it can land after the candidate is cut.
Once it is on `main`, a stable tag is [refused](../operations/release.md#the-gate-records-its-verdict-and-publish-reads-it) until a gate run has passed every leg for the candidate's commit.
Until then nothing in the publish check asks for it, because the check reads its list of legs from the tagged tree, so Q1562 is a `2.3-gate` row.
The candidate pre-flight therefore lists Q1562 beside Q1547, and both may be open when the candidate is cut: each lands between the candidate and the tag.

The leg covers a rename of an idle set.
A drain with jobs queued, the deadline and `Cancel` stay unchecked against GitHub, which the release notes need to say.

## Q1369 and Q1370 ride

Each started with a measurement that could come back negative, and a tag cannot wait on an answer nobody controls, the rule [1.8 set](release-ladder.md#why-18-exists-rather-than-cutting-20-next) for its soak readings.

- **Q1369:** measured 2027-01-01, and positive: under Kata 3.32.0 the stock runner image starts without the Docker sidecar, and the pod is admitted under Pod Security Admission (PSA) `baseline` and `restricted`.
  The reading was taken on k3s on a GitHub-hosted runner, not on the dogfood cluster's nodes.
- **Q1370:** measured 2027-01-01 on both GKE node images.
  `RuntimeDefault` fails, and so does `RuntimeDefault` for AppArmor alone; a `Localhost` profile for each works and is admitted at `baseline`.
  So it ships, with [the two profiles](../../deploy/node-profiles/rootless-buildkit/README.md) as a cluster prerequisite.

Either ships in `v2.3.0` if its reading is positive and its dogfood job lands before the candidate, and [the candidate waits](#what-the-candidate-waits-for) for that.
If its reading is negative, it moves to a later release and the tag does not wait.
