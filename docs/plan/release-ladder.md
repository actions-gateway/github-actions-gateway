# Release ladder to `v2.0.0`

> **Status: shape decided 2026-08-09.** How many releases stand between here and the v2 General Availability (GA) cut, what each carries, and what is deliberately not scheduled at all.
> Per-release detail lives in the individual plans; this page is the map between them.

## Why this exists

The backlog answers "what is next" and the individual release plans answer "what is in this one".
Neither answered **"how many more releases before `v2.0.0`, and what is punted past it"**, so the roadmap's near-term section accumulated work with no release behind it: on 2026-08-09 it listed twelve items, nine of which carried no release gate, under a heading that reads *"Work that is scoped and actively being built"*.

That is a page telling adopters nine things are in progress when they are waiting on demand, a prerequisite, or hardware nobody has.

## The ladder

| Release | Carries | Gate |
|---|---|---|
| **1.4** | Shipped scope: cross-namespace proxy sharing, the runner template library, v2 capacity gauges, the v1alpha1 apiserver warning, and the abandoned-run recovery | [release-1.4.md](archive/release-1.4.md) |
| **1.5** | Q712 runner-group binding, Q713 default-tier latency series, and Q726 multi-label runner sets, all shipped, plus the marketing reconciliation | [release-1.5.md](archive/release-1.5.md) |
| **1.6** | The ARC-parity ports: Q719's RWX storage validation, shipped 2026-08-24 ([worker-shared-storage.md](../operations/worker-shared-storage.md)), then Q727, which closed 2026-08-25 as a documented decline rather than a build | [release-1.6.md](archive/release-1.6.md) |
| **1.7** | Untrusted-PR CI on Kata: Q408 Phases 2 to 5, shipped and closed 2026-08-28, the in-cluster registry pull-through mirror and the tight egress policy that let the docs stop saying "trusted CI only" ([secure-multi-tenant-oss-ci.md](secure-multi-tenant-oss-ci.md)) | [release-1.7.md](archive/release-1.7.md) |
| **1.8** | The scale-set drain recovery Q1029 gated on (closed 2026-09-07), plus the two v2 GA soak readings (Q1059, Q1060), which rode and closed positive on 2026-09-14, and the Phase 2 alias decision (Q452), taken 2026-09-07: the release that gathered the evidence 2.0 is parked on, shipped as `v1.8.0` on 2026-09-14 | [release-1.8.md](archive/release-1.8.md) |
| **1.9** | The Rule 4b overlap: `v2` served beside `v2beta1`, storage still `v2beta1`. The admission reject plus pre-upgrade check from Q1085, then [v2-ga.md](v2-ga.md) Phase 2, then the validating webhooks retyped onto `v2` (Q1150) | [release-1.9.md](archive/release-1.9.md) |
| **1.10** | The storage advance: `v2` becomes the storage version and Q1086's sweep rewrites every stored object, with every version still served. Gated with it, three scale-set correctness fixes (Q1152, Q1153, Q1154) and the per-set egress-audit flag (Q1069) | [release-1.10.md](archive/release-1.10.md) |
| **2.0** | v2 GA: four coupled removals, `v1alpha1`, `v2alpha1`, `v2beta1`, and classic acquisition, in one apply on clusters 1.10 has already migrated. Scoped 2026-10-09; widened 2026-10-25 to gate on Q555's flaky-job detection and the recovery rows split from it; shipped as `v2.0.0` on 2026-11-17 | [v2-ga.md](v2-ga.md) |
| **2.1** | Automatic recovery, finished: the dogfood readings flaky-job detection and the first retry class shipped without, the remaining futility checks and job-granular re-run; the two retry classes named after the first are punted ([release-2.1.md](release-2.1.md#explicitly-out-of-scope)). Scoped 2026-11-09 as the release's headline | [release-2.1.md](release-2.1.md) |
| **2.2** | Recovery an operator can scope, switch off and follow: re-run the disrupted job alone, act on the job the runner held, honour `maxEvictionRetries: 0`, and keep a cancelled run's re-run across an AGC restart; no new retry class. Four rows of the November security audit's tail gate beside it (Q1378, Q1437, Q1373, Q1334). Scoped 2026-12-06; shipped as `v2.2.0` on 2026-12-25 | [release-2.2.md](archive/release-2.2.md) |
| **2.3** | Bugs and security: image digests baked into the published chart (Q1354) and scale sets the AGC drains and deletes itself (Q1344), with the fixes since `v2.2.0`. Three hardened worker templates ride, all landed: Kata without Docker (Q1369), rootless BuildKit (Q1370) and rootless Docker (Q1564). Scoped 2026-12-26 | [release-2.3.md](release-2.3.md) |
| **2.4** | Tenant visibility: cost attribution and per-tenant observability. A placeholder, not scoped | [release-2.4.md](release-2.4.md) |

## Why 1.6 exists rather than folding into 1.5

**Revised 2026-08-09.** This section originally rested on two capability drops that go permanent at `v2.0.0`, and one of them closed while the page was being written: [Q766](arc-parity.md) ported the abandoned-run recovery to the ScaleSet tier inside 1.4, so it is shipped rather than scheduled.
The surviving one was Q726, where `v1alpha1` put no ceiling on `runnerLabels` while `v2beta1` enforced exactly one and the godoc's workaround was to stay on a `v2alpha1` Classic set, which `v2.0.0` removes.
Closed 2026-08-11: `v2beta1` registers every label, so the escape hatch is no longer load-bearing.

So 1.6 is not the pre-2.0 repair slot any more.
What justifies it is Q719 and Q727, which are the last two [ARC parity](arc-parity.md) gaps and cannot compress into 1.5: Q727 is `L` and strictly depends on Q719's `ReadWriteMany` validation, and 1.5 already carries three `M` items plus a marketing body of work.
Q719 closed on 2026-08-24, which settled the dependency and left 1.6 resting on Q727 alone; Q727 then closed on 2026-08-25 as a permanent decline of ARC's mechanism ([q727-container-steps.md](q727-container-steps.md)).

The soak argument is unchanged and still favours a separate minor.
`v2-ga.md` Phase 1 requires no incompatible `v2beta1` shape change across at least two minors of real use; 1.4 and 1.5 are those two, so 1.6 lands the ports without restarting the clock.

Q719 has landed, so the rung now has contents.

**Settled 2026-08-25, when 1.5 had tagged and the call came due.** The question this section framed, whether a rung resting on one item is worth cutting, turned out not to be the question.
`semver-floor.sh v1.5.0` reports the floor at MINOR off nine merged changes that alter the shipped artifact, so 1.6 is forced whatever Q727 does, and the ladder's worry about a thin minor was about a release that no longer exists.
What Q727 decided was the release's *theme*, not whether there was one — and it decided it as a decline, so 1.6's parity content is a docs change riding on those nine merged features.
[release-1.6.md](archive/release-1.6.md) carries the measurement and the scope.

## Why 1.8 exists rather than cutting 2.0 next

**Added 2026-09-07, when 1.7 had tagged and the ladder read straight to 2.0.** The GA rung is parked on [v2-ga.md](v2-ga.md)'s Phase 1 soak, and on that day the soak had one criterion elapsed and two unmeasured: criterion 1 held across `v1.4.0` to `v1.7.0`, criterion 2 was unmet on one kind, `EgressProxy`, which the dogfood setup deliberately does not create while the other four are applied, and criterion 3 had no round-trip reading across the served versions.
Labelling `2.0-gate` rows then would have published a target on evidence nobody had, which is the dishonesty this page exists to remove.

`semver-floor.sh v1.7.0` read **FLOOR: NONE** the same day, so nothing forced a release either; what the ladder needed was a rung whose deliverable is the evidence.
[release-1.8.md](archive/release-1.8.md) is that rung: Q1029, a measured drain-recovery defect closed 2026-09-07, is the one gating row and the reason an operator upgrades, and the two soak readings ride because a measurement that may come back negative cannot be scheduled against a tag.
A negative reading is the rung working: it names the `v2beta1` shape fix GA is gated on finding first.

## Why 1.9 exists: the storage version cannot advance in the same release that introduces `v2`

**Added 2026-09-08**, when [retiring `v2beta1` at `v2.0.0`](v2beta1-retirement.md) put the ladder's shape in question and the gap turned out to predate that decision.

[v2-ga.md](v2-ga.md)'s Phase 2 read *add `v2` to each kind, mark it storage*, and Phase 3 *storage migration, then drop the superseded versions*, with both inside the `v2.0.0` cut.
That introduces `v2`, advances storage to it, and removes every other served version on one tag.
Kubernetes' [deprecation policy](https://kubernetes.io/docs/reference/using-api/deprecation-policy/) rule #4b says the storage version "may not advance until after a release has been made that supports both the new version and the previous version", and no such release existed on this ladder.

The rule is a convention rather than something the apiserver enforces, so what it is worth is the question, and the answer is **rollback**.
Once stored objects are rewritten as `v2`, a cluster cannot go back to a release whose CustomResourceDefinitions do not define `v2`.
Without an overlap release that destination is `v1.8.0`, which makes the `v2.0.0` upgrade the one with no way back.
It is already the largest this project asks anyone to make, carrying the `v1`→`v2` migration and four removals.

The overlap release is also the only place the `v2beta1` ↔ `v2` conversion edge runs before it is mandatory.
Phase 1's soak validates `v2beta1`'s shape; it says nothing about a conversion that does not exist yet.

So 1.9 serves `v2` beside `v2beta1` and changes no storage version, and the storage marker moves from Phase 2 to Phase 3.
It is deliberately thin: the work is Phase 2, which is already scoped, plus the two operator-facing halves of Q1085 that want to land before the removal rather than with it.

## Why 1.10 exists: the storage advance cannot share an apply with the removals

**Decided 2026-10-09 by the maintainer, when 2.0 was scoped.**

Phase 3 cannot be one CustomResourceDefinition apply.
The apiserver will not drop a version from a CRD's `spec.versions` while `status.storedVersions` lists it, and every 1.x cluster lists `v2beta1` there, so an operator has to pass through a state where `v2` is storage, every version is still served, and the stored objects are being rewritten ([v2-ga.md](v2-ga.md#the-storage-advance-needs-a-state-between-two-applies) has the contract and its source).

That state could have been a release or a step:

- **A `1.10` rung**, chosen: it carries the storage advance and Q1086's sweep with every version served, so `v2.0.0` is the four removals in one apply.
  It is a non-breaking minor, and rollback from it reaches `v1.9.0`, which already serves `v2`.
- **No rung**: `v2.0.0` would have shipped two CRD bundles and a three-step upgrade, apply, sweep, apply.
  It saved a release, and made the one breaking upgrade a procedure an operator can stop halfway through.

Nothing else forced either.
Rule 4b was satisfied by `v1.9.0`, and `semver-floor.sh v1.9.0` read `FLOOR: NONE` on 2026-10-09 over two commits.
So the rung is justified by sequencing rather than by content, which is new on this ladder, and the maintainer gave it content in the same decision: three scale-set correctness fixes and the per-set egress-audit flag gate it beside the storage advance, and three more items ride ([release-1.10.md](archive/release-1.10.md#scope-ledger)).

For the backlog it means the removals wait for the `1.10` tag: once a served version is gone from `main`, the next tag cut from it is `v2.0.0`.

## Why there is no 1.11 rung

**Decided 2026-11-01 by the maintainer, when the post-1.10 window was ready to cut.** `semver-floor.sh v1.10.0` read `FLOOR: MINOR` that day over 23 commits reaching the released surface, among them the automatic-recovery rows 2.0 was widened to gate on (Q555, Q1181, Q1183, Q1178) and the opt-in in-cluster cache server (Q215).
The window rides into `v2.0.0` rather than shipping as `v1.11.0`.
The removal rows (Q1167, Q273, Q264, Q1107) had not started, and their blocker, the `1.10` tag, had cleared on 2026-10-27.

**The hold has a deadline that is not the ladder's.** `v1.10.0`'s default worker image runs `actions/runner` 2.338.1, and `check-runner-window.sh` measured on 2026-11-01 that 2.338.2, published 2026-10-26, leaves it 24 days of GitHub's update window: about 2026-11-25, after which GitHub stops queueing jobs to those runners with no error.
So `v1.10.1` was to be cut from a `release-1.10` branch whatever `v2.0.0` did, per [Patch releases and backports](../operations/release.md#patch-releases-and-backports), with the runner bump (#2170) and a fix for the worker wrapper on Kubernetes 1.33 and 1.34.
Decided 2026-11-06 by the maintainer: Q1284 raised `v2.0.0`'s floor to 1.35, so an operator below it has to upgrade the cluster before taking `v2.0.0`, and the patch was the path past that date without one.
It was not cut before the window closed, and on 2026-12-13 the maintainer closed Q1261 as moot: a `v1.10.0` worker already gets no jobs, so the way out is the cluster upgrade and `v2.x`, not a patch.
`v2.0.0`'s notes therefore enumerate from `v1.10.0`, so their **Everything since** section carries this window as well as the removals.

## What is punted past `v2.0.0`

Not scheduled, and that is a decision rather than an oversight.
Each waits on a real signal, and each carries a revive trigger on the backlog rather than a release:

| Waiting on | Items |
|---|---|
| Recorded demand from an operator | The proxy hardening cluster: [Q565](../queue/Q565.md) rate limiting |
| Hardware nobody has yet | [Q765](../queue/Q765.md) GHES validation on a real appliance |

Q564 was the seventh, revived on the same 2026-08-13 evidence and since shipped, so it left this accounting; Q408 has now followed it, Q566 and Q567 were closed as already shipped, and Q555 was revived on 2026-10-10, so two of the original seven remain in it, which is the set the sentence below counts against.
Its demand was Q725, which had sat in the Queue the whole time.

**None of the original two are back.** The third revival has since shipped and left this accounting: Q555, now flaky-job detection, whose trigger was an operator ask, and the maintainer ruled on 2026-10-10 that this repository's own CI is one; the prerequisite it also listed had been met since 2026-07-05 ([draft](q555-flaky-job-retry.md#the-prerequisite-already-exists)).
The revival before it shipped too: Q408 waited on an operator ask plus a measurement, its trigger fired by 2026-08-13 because the maintainer is the operator asking for untrusted-PR CI, and it landed on 2026-08-28, leaving this accounting the way Q564 did.
That is the trigger list working three times rather than a rule being bent, and it is what narrowed the rule above.
The two left in the table have never been revived.
Q566 left without one: the in-cluster TLS it asked for shipped on 2026-05-23, before the row was filed from a stale design note, so it was closed on 2026-10-10 as a gap the code never had.
Q567 left the same way on 2026-10-27: the v2 API gives every `EgressProxy` its own pool and lets a `RunnerSet` name one with `spec.proxyRef`, which is the per-group pool it asked for.

The proxy cluster is the clearest case and the one most likely to be re-litigated.
[release-1.4.md](archive/release-1.4.md) shelved all four together with the reasoning that they are a coherent release theme, and recorded in the same breath that **none had demand recorded against it**.
That still holds of Q565, the one left, and Q564 leaving on a recorded ask, then shipping, is the reasoning working rather than failing.
A theme with no demand is a theme, not a release.

## The rule this establishes

**The roadmap's near-term section means "not waiting on an outside signal".** An item that waits on demand, on an unbuilt prerequisite, or on hardware belongs in Deferred with a revive trigger, and surfaces on the roadmap under *Exploring / longer-term*.

This is enforceable rather than aspirational: `roadmapcheck` already binds each roadmap bullet to its backlog rows and requires a near-term bullet to name at least one Queue row.
Parking an item moves the row to Deferred, which moves the bullet, which the gate checks.

**Narrowed 2026-08-18.** This rule originally read *"committed to a named release"*, which is a stronger claim than the gate makes and than the ladder can keep.
The two coincide only while every ungated item is also parked, and a revive trigger firing breaks that: Q408 and Q564 came back to the Queue on 2026-08-13 with their triggers fired, so rule 4 moved both bullets into near-term with no release to name (Q564 has since shipped, taking its bullet off the roadmap).
Restoring the stronger reading needs either an invented gate label, which publishes a target nobody chose, or a re-parked row whose trigger has fired, which is the dishonesty this page exists to remove, pointed the other way.
Naming a release is the narrower claim the `X.Y-gate` label carries on its own, so near-term holds both gated and ungated work (Q843).

The failure mode to watch is the comfortable one: leaving an item in the Queue because parking it feels like giving up.
Deferred is not a graveyard here, it is a trigger list, and every row in it names the event that revives it.

## What this does not decide

**Applied 2026-08-09.** The seven punted items moved to Deferred with the triggers this page names (two of them still are), and Q719 and Q727 took the `1.6-gate` label, which is what shows the target where an adopter reads it.

That does not make 1.6 a decided release.
The labels encode the target, and the reading above still governs: if both items slip on demand, the labels come off rather than an empty tag being cut.
[release-1.6.md](archive/release-1.6.md) was written on 2026-08-25, when 1.5 had tagged, on the same evidence the other release plans use.

**1.7 was added on the same day, and it is a re-theme rather than a new rung.** Untrusted-PR CI on Kata (Q408, [secure-multi-tenant-oss-ci.md](secure-multi-tenant-oss-ci.md)) was weighed for 1.6 and moved out: it is a threat-model deliverable, where the ARC ports are migration blockers, and Kata already makes Docker-in-Docker unprivileged, so neither axis advances the other.
Q408 takes the `1.7-gate` label, which shows that target the same way the 1.6 labels did.

The one hard constraint the ladder encoded — Q726 landing before `v2.0.0`, since 2.0 removes the `v2alpha1` escape hatch its godoc pointed at — is satisfied: it landed in 1.5.
Its `1.5-gate` label is what enforces that, a release earlier than strictly required.
