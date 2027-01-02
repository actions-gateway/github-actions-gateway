# Release 2.4 Milestone Definition

> **Status: placeholder, 2026-12-26.** It names the direction 2.4 explores, and nothing in it is scoped.
> The next groom fills in the rows, and may change the theme.

## The direction: tenant visibility

2.4 explores cost attribution and per-tenant observability: what each tenant's runners cost, and what a tenant can see of its own.
Two measurements would launch with it: the published benchmark (Q198), and what running GitHub Actions Gateway (GAG) costs a single team against Actions Runner Controller (ARC) (Q1308).

No operator demand for this theme is recorded here, and none was looked for when this page was written.

## What already ships

A row for this theme has to name what these lack, and nobody has yet compared them against what a tenant or a budget owner needs:

- [Live per-tenant cost attribution](../operations/cost-attribution.md): OpenCost and Kubecost queries over the namespaces and labels GAG already sets.
- [The budget dashboard](../operations/observability-dashboards.md#budget-dashboard): pod-hours and job counts per tenant and runner shape, priced by a rate the reader types in.
- [The tenant dashboard](../operations/observability-dashboards.md#tenant-dashboard): one tenant's controller and egress proxy.

## Scope ledger

Per the [scope-ledger convention](../development/maintaining-backlog.md#cutting-a-release-the-scope-ledger).
No row carries `2.4-gate`, and there are no rows yet for cost attribution or per-tenant observability.

| Q-ID | Item | Gates? | Status |
|---|---|---|---|
| [Q1308](../queue/Q1308.md) | Measure what running GAG costs a single team against ARC | undecided | 🔲 open |
| [Q198](../queue/Q198.md) | Publish a quantified benchmark or case study | undecided | 💤 deferred until a scale run is funded or real-cluster data exists |
| Q1564 | Ship a rootless Docker template for jobs that need Docker without Kata | rides | ✅ landed; its dogfood job first runs on the next candidate |
| - | RC validated on dogfood | gates | 🔲 no candidate cut |

## What the groom has to answer

- What a tenant or a budget owner cannot find out today with the three pieces above.
- Whether anyone has asked for it, or what would show that they want it.
- Whether the scale run Q198 waits on gets funded, since the benchmark cannot launch with the release until that row's trigger fires.
