# Release 2.2 Milestone Definition

> **Status: draft, not scoped.** Drafted 2026-12-06 from the open backlog while `v2.1.0` waits on its candidate's validation; the headline below is a proposal for the maintainer to accept or replace.
> No item carries a `2.2-gate` label, and none will until the release is scoped, so the [ledger](#proposed-scope-ledger) is a proposal and not a commitment.
> Nothing here is a commitment to a date.

## Why this release would exist

`v2.1.0` finishes automatic recovery's first half and says plainly where it stops.
Its runbook boundary names the limits an operator will meet: a disruption re-run takes the run's own failures with it (Q1434), a disruption in a worker's first seconds can re-run another job's run (Q1465), and a job past its `timeout-minutes` is re-run beside a memory kill (Q1399).
The audit behind Q1434 also found that `maxEvictionRetries: 0`, which the API reference calls the way to turn automatic re-runs off, neither stops the abandoned arm's force-cancel nor stays quiet: it pages the operator on every disruption.

The proposed headline is **recovery an operator can scope, switch off, and follow**: re-run the disrupted job and nothing else, act on the job the runner actually held, honour the off switch, and say which run needs a person when recovery gives up.
That turns most of `v2.1.0`'s stated limits into closed ones, and adds no retry class.

The alternative headline is the November security audit's open tail, [below](#the-alternative-headline-the-security-audits-tail); it is smaller, every finding is low severity, and two of its rows end in a design choice that has not been made.

## What this release must NOT do

**It must not re-run a genuine failure, or widen what it re-runs.** `v2.1.0`'s boundary stands: every arm acts only on a cause GAG observes on facts it owns.
A change that narrows a re-run to the disrupted job is in scope; one that adds a class is not, unless its own dogfood reproduction lands first (R12 in [the recovery design](q555-automatic-recovery-design.md)).

**It must not trade an alert for silence.** Fixing the `maxEvictionRetries: 0` alert storm cannot stop `ActionsGatewayEvictionRetriesExhausted` firing for a set whose budget is genuinely spent.

**It must not ship a blanket opt-in retry**, for the reason `v2.1.0` gave: `spec.flakyRetry` ([appendix G.17](../design/appendix-g-future-enhancements.md#g17-opt-in-auto-retry-for-flaky-jobs-beyond-disruptions)) stays unscheduled.

## Proposed scope ledger

`Gates?` reads `proposed` until the release is scoped; scoping turns each into `2.2-gate` or `rides` and adds the labels in the same change, per the [scope-ledger convention](../development/maintaining-backlog.md#cutting-a-release-the-scope-ledger).
Sizes are the rows' own, and most of the mechanisms are read from source and not run, which each row says.

| Q-ID | Item | Gates? | Status |
|---|---|---|---|
| [Q1429](../queue/Q1429.md) | A disruption re-run takes the run's genuine failures with it | proposed gate | 🔲 open; waits on `v2.1.0`'s Q1394 reading of the single-job call |
| [Q1398](../queue/Q1398.md) | A disruption before its worker's start re-runs the wrong job's run | proposed gate | 🔲 open; first step is measuring how long after a kill a start arrives |
| [Q1427](../queue/Q1427.md) | `maxEvictionRetries: 0` reports every disruption as budget exhausted | proposed gate | 🔲 open |
| [Q1428](../queue/Q1428.md) | `maxEvictionRetries: 0` does not stop the abandoned force-cancel | proposed gate | 🔲 open |
| [Q1430](../queue/Q1430.md) | An abandoned run's re-run wait is lost on an AGC restart | proposed gate | 🔲 open |
| [Q1230](../queue/Q1230.md) | Never-started preemption and eviction victims re-run instead of cancel | proposed gate | 🔲 open |
| [Q1255](../queue/Q1255.md) | Make `increase()`-based alerts see a lazily created counter's first count | proposed gate | 🔲 open; measure with a `promtool` rule test first |
| [Q1431](../queue/Q1431.md) | `FlakyJobDetected` names a run with no repository | proposed ride | 🔲 open |
| [Q1399](../queue/Q1399.md) | Tell a kill's fail-fast siblings from a timed-out job | proposed ride | 🔲 open; needs `Checks: read`, optional for the App |
| [Q1404](../queue/Q1404.md) | Recover two fail-fast matrices that each lost a leg behind a gate | proposed ride | 🔲 open |
| [Q1388](../queue/Q1388.md) | An out-of-memory raise no node can hold spends the run's whole budget | proposed ride | 🔲 open; operators have a workaround in `maxRequests.memory` |
| [Q1408](../queue/Q1408.md) | Re-run a job killed at the limit all pods share, with no tenant cause | proposed ride | 🔲 blocked on `v2.1.0` and a dogfood reproduction of its own |
| Q1457 | Fail a reason the oom-reporter writes that the AGC does not know | proposed ride | 🔲 filed by #2541, not yet on `main` |
| Q1459 | Name the oom-reporter's socket, interval and namespace flags alike | proposed ride | 🔲 filed by #2541, not yet on `main`; it keeps the old spellings as hidden aliases for one release |
| - | RC validated on dogfood | gates | 🔲 no candidate cut |

## Why the proposed gates gate

### Q1429 and Q1398

These are the two limits `v2.1.0` states on the boundary (Q1434, Q1465), and closing them is the headline.
Q1429 is a change of shape rather than a flag: the disruption arms call inside a 15-minute window, and a job-scoped decision needs the run concluded, which the out-of-memory class gets by parking the re-run.

### Q1427 and Q1428

The documented off switch does not switch recovery off, and the runbooks tell operators to use it: tenant onboarding's read-only `Actions` path and a workload that fails consistently.
An operator who follows them is paged on every disruption and still has runs force-cancelled.

### Q1430 and Q1230

Each leaves a run cancelled or re-run against the boundary, on an event the release cannot prevent: an AGC rescheduled during a starved pool, or a worker preempted while still `Pending`.

### Q1255

Q1427's fix is only checkable through the alert it calms, and the alert may already miss a set's first exhausted budget.
Measuring it is cheap, and its answer decides whether the alerts the headline relies on can be trusted.

## Explicitly out of scope

| Q-ID | Item | Why it is out |
|---|---|---|
| [Q1432](../queue/Q1432.md) | Let a workflow or job opt out of the automatic re-run | Filed from an audit, with no request on record; Q1429 removes one case it protects against, a deploy that failed on its own being re-run beside a disrupted sibling, and leaves the deploy that was itself disrupted. |
| [Q1391](../queue/Q1391.md) | A removed pull request's merge-group run is still re-run | Closing it needs a wider GitHub App permission than onboarding grants, and the row's open question is whether the saving is worth that; it costs one slot per disrupted job. |
| [Q1315](../queue/Q1315.md), [Q1316](../queue/Q1316.md) | The two retry classes `v2.1.0` punted | Unchanged from [`v2.1.0`'s reasons](release-2.1.md#explicitly-out-of-scope): no discriminator separates either from a tenant's own failure. |

## The alternative headline: the security audit's tail

The [November audit](security-audit-2026-11.md)'s open rows would make a coherent release on their own, and could ride this one instead:

- [Q1378](../queue/Q1378.md): a direct-egress gateway's workload policy opens GitHub to a proxied gateway's workers in the same namespace, while their status reads `Proxied`.
- [Q1379](../queue/Q1379.md): a tenant can pre-claim scale-set names in an org it cannot reach; the fix is a design choice between two directions.
- [Q1384](../queue/Q1384.md): make projection names injective; the cost is renaming objects operators may already see.
- [Q1344](../queue/Q1344.md): drain-then-delete for a renamed set, or the documented residual; an open choice.
- [Q1373](../queue/Q1373.md) and [Q1437](../queue/Q1437.md): a GMC Deployment's ServiceAccount, and projections an EgressProxy delete may leave behind (the second is unmeasured, and an envtest reading may close it).
- [Q1334](../queue/Q1334.md), [Q1350](../queue/Q1350.md), [Q1396](../queue/Q1396.md): an admission warning for an unlisted GHES host, narrower FQDN blob egress, and the `privileged-dind` memory limit that does not bound a job's containers.

Every confirmed finding is low severity, and Q1379 and Q1344 cannot be built until their design choice is made, so as a headline it would gate on decisions rather than work.
As riders, Q1378 and Q1437 are the strongest: one misreports an isolation property, and the other may close with one test.

## Decisions this draft leaves open

- **The headline.** Recovery as above, the security tail, or both with one of them riding.
- **Whether Q1459's flag renames ship here.** Each release that ships the reporter without them is one more release whose spellings the aliases have to cover.
- **The release ladder.** The [ladder](release-ladder.md) gains a 2.2 rung when the release is scoped, not before, since `make release-ladder-check` holds a rung's ledger to its labels.
