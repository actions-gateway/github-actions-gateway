# Q1344: Drain, then delete, the scale set a rename or delete leaves behind

**Status:** designed, not built.
[Q1344](../queue/Q1344.md) builds it for `v2.3.0`.
The [24-hour deadline and the choice of action at it](#a-deadline-ends-a-drain-that-cannot-finish) were decided on 2026-12-27.
Statements about GAG's code were read at `c328e71ab` on 2026-12-27.
Statements about GitHub cite a measurement or say there is none.

When a `RunnerSet` gives up a scale-set name, the Actions Gateway Controller (AGC) will keep serving that name until its queue is empty, delete the scale set at GitHub, and only then let another tenant claim the name.
This page calls that *retiring* the scale set.
A set gives up a name when its first `runnerLabel` changes or when the `RunnerSet` is deleted.

[Investigation J](q1344-scaleset-delete.md) is why the order matters: GitHub deletes a scale set that still has a queued job, the job stays queued, and the next scale set of that name receives it.

## The five answers

| Question | Answer |
|---|---|
| Where does the claim live? | In `RunnerSet.status`, written before the scale set is registered, so a rename never opens a gap. On a delete, the finalizer keeps the object and its claim. |
| What says the queue is empty? | Two zero readings of GitHub's queued and assigned counts, with one unanswered poll between them that offered a free slot. |
| What ends a drain that cannot finish? | A deadline, 24 hours by default. The AGC then deletes the scale set, frees the name and reports the jobs left behind. A set can ask for those jobs to be cancelled first. |
| What if GitHub never answers the delete? | The AGC retries for 10 minutes past the deadline and then releases. If no AGC is running, the Gateway Manager Controller (GMC) releases the finalizer. |
| What about a rename back, an upgrade or a rollback? | A name its own gateway wants again stops retiring and keeps its scale set. A rollback falls back to today's behaviour. |

## What the code does today

- A rename stops the old listener and starts one on the new name in the same reconcile (`ensureScaleSetListener`, [`runnerset_scaleset.go`](../../cmd/agc/internal/controller/runnerset_scaleset.go)).
  The old name survives only in that listener's in-memory handle.
- A delete stops the listener and removes the finalizer `actions-gateway.com/agentpool-cleanup` at once (`reconcileDelete`, [`runnerset_controller.go`](../../cmd/agc/internal/controller/runnerset_controller.go)).
  The worker pods are owned by the `RunnerSet`, so jobs still running die with it.
- Admission counts a claim for every stored `RunnerSet`, one being deleted included, and reads only the first label in its spec (`Of`, [`scalesetscope.go`](../../cmd/gmc/internal/scalesetscope/scalesetscope.go)).
- A set whose gateway is not stored has no GitHub scope, so deleting a gateway also frees its sets' names for other tenants.
- If the AGC goes first, nothing removes the finalizer.
  The set, and its namespace, stay `Terminating` until someone [clears it by hand](../operations/troubleshooting.md#tenant-namespace-stuck-terminating-on-agentpool-cleanup-finalizers).

## The claim is recorded in status before it is needed

`RunnerSet.status` gains one optional list, keyed by `name`:

```yaml
status:
  scaleSets:
    - name: ci-large                       # the live name
      gitHubURL: https://github.com/acme
      id: 31
    - name: ci                             # given up, still draining
      gitHubURL: https://github.com/acme
      id: 29
      retiringSince: "2026-12-27T20:26:00Z"
```

The AGC writes `name` and `gitHubURL` **before** it registers a scale set, and `id` once it has opened a session on it.
The old name is therefore already recorded when an operator edits the label, and stays claimed whether or not an AGC or GMC is running at that moment.
Recording it in reaction to the rename would leave a gap between the stored edit and the AGC's next write.

An entry whose name is not the set's first label is retiring.
That is derived from the spec on every reconcile, so a restart needs no other state.
`retiringSince` only starts the clock.
On a delete, every entry is retiring and the clock starts at `deletionTimestamp`.

### What admission does with an entry

`scalesetscope.Of` adds one claim per entry, scoped by the entry's own `gitHubURL`, so the name stays claimed after the gateway is deleted.
Three rules differ from a claim in the spec:

- **It refuses only a write that newly takes the name.** An update that keeps its label and gateway ignores retiring claims, so an entry cannot freeze another tenant's existing set.
- **It does not refuse the same gateway.** A set may take a name that another set of its gateway is retiring, or that a set of its gateway being deleted still holds.
  [Handing a name over](#a-name-its-own-gateway-wants-again-stops-retiring) covers what follows.
- **It does not raise `ScaleSetNameCollision`.** A retiring claim ends without anyone acting on it.

The refusal says the name is being retired and when the deadline falls.
It withholds a holder in another namespace, as [the existing message does](../../cmd/gmc/internal/webhook/v2/scaleset_scope.go).

### Why status, given the rule against it

[api-review.md](../development/api-review.md#status-reports-it-does-not-control) says never to rest a spec decision on a value only status carries, because status can be lost.
This is a deliberate exception, for two reasons.
Nothing else can hold the value: GitHub does not say which `RunnerSet` created a scale set.
And losing it fails to today's behaviour, where the name is freed and the scale set is left behind, so a loss costs the improvement and nothing else.

| Alternative | Why not |
|---|---|
| An annotation | A tenant who can edit the set can remove it and free the name early, and `kubectl replace` drops it. |
| A ConfigMap in the tenant namespace | The GMC would need to read ConfigMaps in every tenant namespace to answer an admission request. |
| A new cluster-scoped claim kind | It survives the namespace, which nothing else does. It also adds a CRD, a cluster-wide write grant for each AGC, and objects that need their own cleanup. |
| Forbidding the rename | It tightens validation on a shipped field, which a minor may not do, and does nothing for a delete. |

## Two zero readings and an unanswered poll say the queue is empty

GitHub reports `totalAvailableJobs` (queued, assigned to nobody) and `totalAssignedJobs` (assigned and not finished, running jobs included) on every session response.
The queue is empty when all of these hold, in order:

1. A session refresh reads zero for both counts.
2. A poll sent after it, offering at least one free slot, comes back with no message.
3. A second refresh, at least 60 seconds after the first, reads zero for both again.
4. The listener holds no deferred job and no message waiting on a job.

Any other answer starts again at step 1.

The two readings follow the rule that already ends a held assignment (`reconcileDeferred`, [`listener.go`](../../cmd/agc/internal/scalesetlistener/listener.go)): a count can briefly trail a fresh assignment.
The poll is there because **this repository has no live reading of a non-zero `totalAvailableJobs`**.
The behaviour of a free slot is measured: with two jobs queued, a poll offering none returned nothing, and raising the offer to one delivered a job ([Investigation E2](archive/q264-scale-set-protocol-phases.md)).
A poll that offers a slot and gets nothing is therefore evidence of an empty queue even if the count turns out to mean something else.

The poll waits for the first zero reading so that a set with no room does not claim a job it cannot run.
A claimed job reads as assigned and is out of reach of [GitHub's queue timeout](../why-gag.md).

Two things this signal cannot see:

- **A job the runner group does not admit.** GitHub reported `totalAvailableJobs: 0` for one ([Investigation E](archive/q264-scale-set-protocol-phases.md)).
  The retiring tenant could never have run it, and a successor in a wider group may.
- **A job queued between the last reading and the delete.** It goes to whoever claims the label next, like any job queued after the delete.

## The old name keeps its own listener while it drains

After a rename, one `RunnerSet` has two listeners: the live one, and one that drains the old name.
Today everything about a listener is keyed by `RunnerSet`, so four things have to be split:

- **Saved job state.** Each listener replaces the whole of `guards.json` in the set's guard ConfigMap, so two would erase each other.
  On a rename the AGC stops the old listener, moves that content to a key named for the old scale set and clears `guards.json` in one update, and then starts both.
  The recovery that reads in-flight jobs from this ConfigMap has to read every key.
  The live listener always owns `guards.json`, which is the only key an older AGC reads.
- **Worker capacity.** The live listener's advertised capacity drops by the number of jobs assigned to the old name.
  The old queue is finite and holds up the name, so it goes first.
- **Conditions and gauges.** A listener publishes a healthy baseline when it starts, which would overwrite the live listener's state.
  The draining one reports through the [retirement signals](#what-an-operator-sees) only.
- **Shutdown.** The drain on SIGTERM has to stop both, inside the same 60-second grace period.
  It never waits for a queue to empty: the next AGC reads the entry and continues.

After a delete there is one listener and it stays.
The set keeps its normal reconcile until the drain ends, so worker pods are still reaped and disrupted jobs still recovered.
If its template or proxy is gone, the listener advertises no capacity: an empty queue still retires, and a non-empty one waits for the reference to return or for the deadline.

## The AGC deletes only a scale set it holds the session on

The AGC finds the scale set by the recorded `id`, checks that its name still matches, and deletes it by that `id` while its own session is open.
A 404 counts as deleted.
It then removes the entry or the finalizer.
A crash between those two steps repeats the delete, gets the 404, and finishes.

An entry with no `id` is released with no delete, because this set never served that name.

The session is what stops the AGC deleting a scale set someone else is using, such as Actions Runner Controller (ARC), a GAG install in another cluster, or a tenant in a collision that predates the admission guard.
If the session is refused with a 409, the AGC retries until the deadline and then releases without deleting.
It does not give up earlier, because a session leaked by a hard-killed AGC looks the same and how long GitHub keeps one is unmeasured.
When the gateway already reports `ScaleSetNameCollision=True`, it releases at once without deleting.

**The listener must also survive losing its scale set.** On a 404 it re-creates the session on the `id` it started with, and retries that for as long as it runs (`handlePollError`).
If the scale set itself is gone, no retry can succeed.
It has to look the name up again and create the scale set if it is missing.
This lands first, because it bounds the damage of every wrong delete, an operator's included.

## A deadline ends a drain that cannot finish

A drain fails to finish in two ways.
A queued job may be one nothing can run, because its template is gone or the quota is zero.
Or workflows may still name the old label, so new jobs keep arriving, and GitHub offers no way to stop them.

`RunnerSet.spec` gains an optional `scaleSetDrainTimeout`, a duration.
Unset means 24 hours, applied in the controller so that it can change later.
`"0s"` means do not wait.
It can be changed while a drain runs, on a set that is already `Terminating` too.

Why 24 hours: GitHub ends a job queued for that long, by [the limit why-gag.md cites](../why-gag.md), so whatever was queued at the rename should have run or ended.
**That limit is not measured here for scale sets.** It is also above the 12-hour default of `maxWorkerLifetime`, so a job running at the rename can finish.

### The set says what happens at the deadline

A second optional field, `scaleSetDrainTimeoutAction`, picks one of two actions:

| Value | At the deadline | What it leaves |
|---|---|---|
| `Release` (default) | Deletes the scale set, frees the name, and records a Warning Event with the counts last read | Jobs still queued can reach the next tenant to claim the name |
| `Cancel` | Force-cancels the runs of the jobs still queued, then does the same | Nothing, unless a cancel fails or time runs out |

`Release` leaves the exposure every rename and delete has today, reduced to drains that failed and said so.
It is the default because `Cancel` cannot be undone, and it ends the whole run, jobs on other runners included.

The two are separate fields because they answer separate questions, and any deadline works with either action.
`"0s"` with `Cancel` cancels the queue at once.
There is no value for holding: a long timeout does that.
Like the deadline, unset is resolved in the controller, and the action can be changed while a drain runs.

### How `Cancel` empties the queue

Only an assignment names a job's run, so the AGC has to be given each job before it can cancel it.
Past the deadline the draining listener starts no more workers.
It keeps offering slots, whether or not the set could run a pod, and force-cancels the run of each job it is assigned, as it does for a refused fork pull request ([`fork_refusal.go`](../../cmd/agc/internal/provisioner/fork_refusal.go)).
A force-cancel gives the slot back in under half a second for a job with no runner attached ([Investigation E3](../development/testing.md#the-credential-gated-probe-scenarios)), so one slot can work through a queue.

- **It stops** when no job is waiting, or ten minutes past the deadline.
  A job already running does not hold it.
- **If it stops with jobs left**, it releases as `Release` does, and the Event says how many.
- **It cancels new arrivals too**, while a workflow still names the old label.
- **Recovery must not undo it.** The cancel stays out of the failure ledger, so disruption recovery reads it as somebody's cancel and [does not re-run the jobs](../design/04-operational-flows.md#who-cancelled-an-attempt-q1401).
- **It needs no new GitHub permission.** [Onboarding](../operations/tenant-onboarding.md) already asks for Actions read and write.
- **It cannot run without a session.** If the session is refused, no AGC is running, or the gateway or namespace is being deleted, the name is released with no cancel.

### Whoever renames or deletes the set can set these fields

The choice has to sit on the `RunnerSet`, because GAG cannot tell who is asking: the webhook does not see deletes, and a deleted object does not say who deleted it.
The set's owner is also the one exposed, since it is their jobs that would reach the next tenant.

That works only if the person doing the teardown can edit the set.
Read from the charts, not tried on a cluster:

- **A rename: always.** It is an update to the same object, and Kubernetes permissions do not separate one spec field from another.
- **A delete: unless the install separates the two.** `delete` and `update` are different permissions.
  The charts grant people neither, so each install writes its own roles, and [tenants are expected to manage their own sets](../operations/tenant-onboarding.md).
  Someone with `delete` alone gets whatever the set already says.
- **A GitOps prune:** set the fields in Git before removing the set, or patch it while it is `Terminating`.

### What a slower delete means for an operator

**A delete becomes slower, and that is visible.** `kubectl delete runnerset` does not wait for running jobs today, and kills them.
It will wait for them.
Even an idle set takes over a minute, for the two readings, and a deleted set whose label is still in use keeps accepting jobs until the deadline.
An operator who wants the old behaviour sets `scaleSetDrainTimeout: "0s"`, before the delete or while the set is `Terminating`.

The second of those needs an admission change.
An update to a set being deleted skips the platform checks only when its spec is unchanged (`DeletionOnlyUpdate`, [`validation.go`](../../cmd/gmc/internal/webhook/validation/validation.go)), so a priority class removed from the allowlist would block the edit.
That exemption, and the matching one in the `priorityclass-allowlist-guard` policy, have to accept a change to these two fields alone.

## A delete GitHub never answers still releases the object

While an AGC runs, it retries a failed drain or delete with backoff and reports why.
Ten minutes past the deadline it stops trying and releases.

When no AGC runs, the GMC removes the finalizer from a `RunnerSet` that is being deleted, in three cases:

| Case | When |
|---|---|
| Its namespace is being deleted | At once: the AGC's pod, credentials and role go with it |
| Its gateway is not stored | At once: no AGC will serve it |
| The deadline passed 15 minutes ago | Covers an AGC that cannot start, for example because its credential Secret is gone |

This also fixes the namespace that hangs today.
The scale set stays at GitHub in all three cases, so the GMC logs its name and counts it, and [the operator step](../operations/security-operations.md#retire-a-scale-set-when-its-runner-set-is-renamed-or-deleted) still applies.
The claim cannot outlive the object that holds it.

The GMC only reads `RunnerSet`s today and needs `patch` on them.
That grants nothing it could not already reach: it may bind `agc-tenant-role`, which can update them, to a service account in any tenant namespace.

**Deleting a gateway does not wait for a drain.** It kills running jobs today, and the GMC holds the AGC for at most 90 seconds while that happens.
For a set also being deleted, the AGC tries the scale-set delete once inside that time and releases.
The GMC's hold has to wait for those finalizers as well as for worker pods.
A set that is not being deleted keeps its entries, and re-applying the gateway resumes any drain with its clock still running.

## A name its own gateway wants again stops retiring

If a live set of the same gateway has the name as its first label, the entry stops retiring and its scale set is kept.
The jobs belong to the same tenant, so nothing needs protecting, and refusing the change until the drain ended would hold up a tenant replacing one `RunnerSet` with another.

- **The same set is renamed back.** The draining listener stops, its saved state returns to `guards.json`, and a live listener starts on the kept scale set.
  The name it was briefly renamed to becomes the retiring one.
- **Another set of the gateway takes the name.** The AGC stops the draining listener first, because the scale set has one session, and then drops the old set's entry.
  If the old set is being deleted it is released, and its running jobs end with it as they do today.
- **The scale set was already deleted.** The listener creates a new one under the name, and jobs still queued reach it, as Investigation J measured.

A set in another gateway is refused even in the same namespace, because a different AGC serves it.

## An upgrade or rollback mid-drain falls back to today's behaviour

| Event | Result |
|---|---|
| Upgrade | The new AGC records the live name on its first reconcile. A name given up before the upgrade was never recorded and still needs the operator step. |
| New controllers on the old CRDs | The API server drops the unknown field. The AGC sees its write come back without the entry and handles a rename as today. A delete still drains, on the default deadline, because its claim is in the spec. |
| New GMC, old AGC | A delete releases at once, as today. The new GMC rules never fire early. |
| AGC rollback mid-drain | The old AGC does not know the field and its next status write erases it. A set being deleted is released at once. The old scale set stays, and the operator step applies. |
| GMC rollback mid-drain | Admission frees a renamed set's old name early. The AGC still drains and deletes. |
| Two AGCs during a rollout | The old one can erase entries until it exits. The new one keeps them in memory and writes them back. |

The rollback rows belong in the `v2.3.0` upgrade notes: finish or shorten drains before rolling back.

## What an operator sees

- **`ScaleSetRetiring`**, a `RunnerSet` condition that is `True` while anything is retiring.
  Its reason says whether the drain is progressing, refused the session, or failing on credentials, and its message gives each name, its last counts and its deadline.
- **Events** when a retirement starts and when it ends.
- **`actions_gateway_scaleset_retiring`**, a gauge of entries being retired, and **`actions_gateway_scaleset_retired_total`**, a counter by `outcome`: `drained`, `cancelled`, `deadline`, `served_elsewhere`, `delete_failed`, `handed_over`.
  The GMC has its own counter for finalizers it released.

An alert on any outcome other than `drained`, `cancelled` or `handed_over` finds the scale sets that still need the operator step.

## What stays open

- **A set moved to a gateway on another org or repository** leaves its old scale set behind too, and the new gateway's credentials may not reach it.
  The entry holds the old name until the deadline, then releases it with an Event that points at the operator step.
- **A name freed by any path other than `drained` or `cancelled`** can still pass on its queue.
- **A job queued after the delete** goes to whoever claims the label next, as any job does.
- **Moving an unpinned adoption into the default runner group** stays ruled out, for the reason in [05-security.md](../design/05-security.md#cross-tenant-job-acquisition-via-a-shared-scale-set-name).

## Measurements to take before the delete ships

Nothing here has been run.
These extend Investigation J's probe ([`ssdelete.go`](../../cmd/probe/ssdelete.go)) with a third arm, `drained`, against its existing fixture workflow.
It is [credential-gated](../development/testing.md) and needs the maintainer's go-ahead.

| Reading | If the answer is no |
|---|---|
| With a job queued and capacity zero, does a session refresh report `totalAvailableJobs` above zero? | The poll alone decides, and a set with no room may claim one job it cannot run |
| Does GitHub refuse a second session while the first is open? The repository asserts it from upstream behaviour and has [not measured it](../design/05-security.md#cross-tenant-job-acquisition-via-a-shared-scale-set-name) | Holding the session no longer proves nobody else is serving. The zero counts and the re-creating listener are what remain |
| Does GitHub accept a delete while the caller's session is open? Investigation J deleted with none | The AGC closes the session and deletes at once, leaving a moment in which another client could adopt |
| What happens to a running job when its scale set is deleted at the deadline? | If GitHub ends the job, the deadline has to say so |

GitHub Enterprise Server offers queued jobs for claiming instead of assigning them.
Every reading above is unmeasured there.

## The build

Each step can merge on its own, and nothing is deleted before the last.

1. The listener re-creates a scale set that has gone missing.
2. The probe arm, and its readings recorded here.
3. The status list, written by the AGC, and the admission claims that read it.
4. The GMC's finalizer release, with its `patch` grant in both role files.
5. The draining listener, the empty-queue signal, the two spec fields, and the delete.
   `Cancel` can follow separately.

Each behaviour needs a test that fails without it.
The ones easy to miss:

- a rename stored while no AGC runs still refuses another tenant's claim
- a restart mid-drain keeps the original deadline
- a 409 never leads to a delete
- a rename back during the delete call ends with a working listener
- a namespace deleted with no AGC running finishes
- a run cancelled at the deadline is not re-run by disruption recovery

### Docs that change with the build

- [05-security.md](../design/05-security.md#cross-tenant-job-acquisition-via-a-shared-scale-set-name): the open residual shrinks to [What stays open](#what-stays-open), and the reasoning on this page about claims, sessions and the deadline moves there.
- [security-operations.md](../operations/security-operations.md#retire-a-scale-set-when-its-runner-set-is-renamed-or-deleted): the manual step stops being routine and covers only names given up before the upgrade and retirements that ended without a delete.
- [02-architecture.md](../design/02-architecture.md): the second listener and the split of `guards.json`.
- [troubleshooting.md](../operations/troubleshooting.md#tenant-namespace-stuck-terminating-on-agentpool-cleanup-finalizers) and [the v1 migration guide](../operations/migration-v1-to-v2.md#teardown-order-is-load-bearing-never-delete-the-namespace-first): the namespace no longer hangs, and a set can sit `Terminating` while it drains.
- [migration-from-arc.md](../operations/migration-from-arc.md#rollback): deleting a `RunnerSet` that took over ARC's scale set now deletes that scale set.
  Whether ARC re-creates it is unmeasured.
- The metrics, alerting and API references, and the `v2.3.0` upgrade notes.
