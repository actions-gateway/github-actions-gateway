# Q1344: Drain, then delete, the scale set a rename or delete leaves behind

**Status:** designed, not built.
[Q1344](../queue/Q1344.md) builds it for `v2.3.0`.
The [24-hour deadline and the choice of action at it](#a-deadline-ends-a-drain-that-cannot-finish) were decided on 2026-12-27.
[Two choices](#two-choices-wait-for-the-maintainer) wait for the maintainer.
Statements about GAG's code were read at `c328e71ab` on 2026-12-27.
Statements about GitHub cite a measurement or say there is none.

When a `RunnerSet` gives up a scale-set name, the Actions Gateway Controller (AGC) will keep serving that name until its queue is empty, delete the scale set at GitHub, and only then let another tenant take the name.
This page calls that *retiring* the scale set.
A set gives up a name when its first `runnerLabel` changes or when the `RunnerSet` is deleted.

[Investigation J](q1344-scaleset-delete.md) is why the order matters: GitHub deletes a scale set that still has a queued job, the job stays queued, and the next scale set of that name receives it.

## The five answers

| Question | Answer |
|---|---|
| Where is the name recorded? | Proposed: in `RunnerSet.status`, written before the scale set is registered, so a rename never opens a gap. On a delete, the finalizer keeps the object and its record. [Other places are compared below](#where-the-record-of-a-name-lives). |
| What says the queue is empty? | Two zero readings of GitHub's queued and assigned counts, with one unanswered poll between them that offered a free slot, and no re-run of the old name's jobs waiting in the AGC. |
| What ends a drain that cannot finish? | A deadline, 24 hours by default. The AGC then deletes the scale set, frees the name and reports the jobs left behind. A set can ask for those jobs to be cancelled first. |
| What if GitHub never answers the delete? | The AGC retries for 10 minutes past the deadline and then releases. If no AGC is running, the Gateway Manager Controller (GMC) releases the finalizer. |
| What about a rename back, an upgrade or a rollback? | A name its own gateway wants again stops retiring and keeps its scale set. A rollback falls back to today's behaviour. |

## What the code does today

- A rename stops the old listener and starts one on the new name in the same reconcile (`ensureScaleSetListener`, [`runnerset_scaleset.go`](../../cmd/agc/internal/controller/runnerset_scaleset.go)).
  The old name survives only in that listener's in-memory handle.
- A delete stops the listener and removes the finalizer `actions-gateway.com/agentpool-cleanup` at once (`reconcileDelete`, [`runnerset_controller.go`](../../cmd/agc/internal/controller/runnerset_controller.go)).
  The worker pods are owned by the `RunnerSet`, so jobs still running die with it.
- Admission counts the name of every stored `RunnerSet` as taken, one being deleted included, and reads only the first label in its spec (`Of`, [`scalesetscope.go`](../../cmd/gmc/internal/scalesetscope/scalesetscope.go)).
- A set whose gateway is not stored has no GitHub scope, so deleting a gateway also frees its sets' names for other tenants.
- If the AGC goes first, nothing removes the finalizer.
  The set, and its namespace, stay `Terminating` until someone [clears it by hand](../operations/troubleshooting.md#tenant-namespace-stuck-terminating-on-agentpool-cleanup-finalizers).

## The name is recorded in status before it is needed

`RunnerSet.status` gains one optional list, keyed by `name` and `gitHubURL` together:

```yaml
status:
  scaleSets:
    - name: ci-large                       # the live name
      gitHubURL: https://github.com/acme
      gatewayUID: 5b1f…                    # the gateway object it was served under
      runnerSetUID: 91c0…                  # this RunnerSet object
      id: 31
    - name: ci                             # given up, still draining
      gitHubURL: https://github.com/acme
      gatewayUID: 5b1f…
      runnerSetUID: 91c0…
      id: 29
      retiringSince: "2026-12-27T20:26:00Z"
      deadline: "2026-12-28T20:26:00Z"
```

The AGC writes the name, URL and both UIDs **before** it registers a scale set, and `id` as soon as GitHub has returned it, before opening a session.
The old name is therefore already recorded when an operator edits the label, and stays reserved whether or not an AGC or GMC is running at that moment.
Recording it in reaction to the rename would leave a gap between the stored edit and the AGC's next write.

An entry is retiring when its name is not the set's first label, or its GitHub scope is not that of the set's gateway.
The second half covers a set that keeps its label and moves to a gateway on another organization.
Scopes are compared the way admission compares them (`GitHubScope`), so a different spelling of one URL retires nothing.
That is derived from the spec on every reconcile, so a restart needs no other state.
`retiringSince` starts the clock, and [`deadline`](#the-deadline-is-recorded-not-worked-out) is written with it.
On a delete, every entry is retiring.
An entry that already has `retiringSince` keeps that clock, and the others are marked with the `deletionTimestamp`.

### The AGC acts only on a record held without a break

**The rule: the AGC drains, cancels or deletes a retiring name only if the record of it has never lapsed or been freed.** Once a name has been free, even briefly, the scale set may be another tenant's, and nothing at GitHub says so.

An entry is *held* only if its `runnerSetUID` is the set's own and one of these is true.
Admission, the AGC and the GMC all apply the same test:

| Entry | Held while |
|---|---|
| No `retiringSince` | The gateway with its `gatewayUID` is still stored |
| Has `retiringSince` | Its recorded `deadline` is less than 15 minutes past |

An entry that is not held reserves nothing at admission, is never marked `retiringSince`, and is removed by the next AGC to see it, which does nothing at GitHub.
No later change can make it held again:

- **A gateway deleted and re-created** has a new UID, so an entry from before the deletion stays broken even if the set was renamed in between.
- **A drain in progress when its gateway is deleted** carries on, because the GMC marks every held entry that is already retiring before it lets the gateway go.
  It can, because it holds a finalizer on the gateway.
  An entry it missed counts as broken, so a mistake there leaves a scale set behind and deletes nothing.
- **A set restored by a tool that re-creates objects**, such as Velero, has a new UID, so any entry restored with it is broken.
  Restoring etcd keeps UIDs and status, so a drain resumes from the snapshot, but every other set's records go back to the same moment with it.
- **A live name wanted again** gets a new record.
  Admission checks it against everyone else's, and the AGC writes a new entry for it.
- **A lapsed entry** stays lapsed, because its `deadline` is never rewritten.

### The deadline is recorded, not worked out

`deadline` starts as `retiringSince` plus the timeout in effect, or as the moment of writing if that is later.
When the timeout changes, by an edit or a new default, the AGC moves it:

- **A longer timeout** moves it later, to `retiringSince` plus the new timeout.
  This stops ten minutes past the recorded deadline, when the AGC gives up, which leaves five minutes before the record lapses.
- **A shorter one** moves it earlier, but never to before the moment of writing.
  `"0s"` an hour into a drain therefore means "now", and the AGC still has its ten minutes to cancel and delete.
  A deadline already reached is not moved again.

Working it out from the timeout each time would fail both ways.
A shorter timeout would put the deadline in the past and free the name with its jobs still queued, and a longer one would revive a record that had lapsed.

### What admission does with an entry

`scalesetscope.Of` also counts each held entry, scoped by the entry's own `gitHubURL`, so a retiring name stays reserved after the gateway is deleted.
The live name does not: it is freed with its gateway, as it is today.
Four rules differ from a name in the spec:

- **It refuses only a write that newly takes the name.** An update that keeps its label and gateway ignores retiring names, so an entry cannot freeze another tenant's existing set.
- **It does not refuse the same gateway.** A set may take a name that another set of its gateway is retiring, or that a set of its gateway being deleted still holds.
  [Handing a name over](#a-name-its-own-gateway-wants-again-stops-retiring) covers what follows.
- **It does not raise `ScaleSetNameCollision`.** A retiring name is freed without anyone acting on it.
- **It lapses 15 minutes after its deadline**, by the test above, so a name is freed even if nothing is running to remove it.

The refusal says the name is being retired and when the deadline falls.
It withholds a holder in another namespace, as [the existing message does](../../cmd/gmc/internal/webhook/v2/scaleset_scope.go).

### Why status, given the rule against it

[api-review.md](../development/api-review.md#status-reports-it-does-not-control) says never to rest a spec decision on a value only status carries, because status can be lost.
This is a deliberate exception, for two reasons.
Nothing GAG reads elsewhere holds the value: the scale-set fields it decodes ([`types.go`](../../scaleset/types.go)) name no owner.
Whether GitHub returns more than that is unmeasured.
And losing it fails to today's behaviour, where the name is freed and the scale set is left behind, so a loss costs the improvement and nothing else.

| Alternative | Why not |
|---|---|
| An annotation | A tenant who can edit the set can remove it and free the name early, and `kubectl replace` drops it. |
| A ConfigMap, or an object of its own | Still open: [compared below](#where-the-record-of-a-name-lives) |
| Forbidding the rename | It tightens validation on a shipped field, which a minor may not do, and does nothing for a delete. |

## Two zero readings and an unanswered poll say the queue is empty

GitHub reports `totalAvailableJobs` (queued, assigned to nobody) and `totalAssignedJobs` (assigned and not finished, running jobs included) on every session response.
The queue is empty when all of these hold, in order:

1. A session refresh reads zero for both counts.
2. A poll sent after it, offering at least one free slot, comes back with no message.
3. A second refresh, at least 60 seconds after the first, reads zero for both again.
4. The listener holds no deferred job and no message waiting on a job.
5. The failure ledger holds no re-run for the old name, waiting or being recovered.

Any other answer starts again at step 1.

The two readings follow the rule that already ends a held assignment (`reconcileDeferred`, [`listener.go`](../../cmd/agc/internal/scalesetlistener/listener.go)): a count can briefly trail a fresh assignment.
The poll is there because **this repository has no live reading of a non-zero `totalAvailableJobs`**.
The behaviour of a free slot is measured: with two jobs queued, a poll offering none returned nothing, and raising the offer to one delivered a job ([Investigation E2](archive/q264-scale-set-protocol-phases.md)).
A poll that offers a slot and gets nothing is therefore evidence of an empty queue even if the count turns out to mean something else.

The poll waits for the first zero reading so that a set with no room does not take a job it cannot run.
That job would then sit assigned to a set that cannot start it.

Two things this signal cannot see:

- **A job the runner group does not admit.** GitHub reported `totalAvailableJobs: 0` for one ([Investigation E](archive/q264-scale-set-protocol-phases.md)).
  The retiring tenant could never have run it, and a successor in a wider group may.
- **A job queued between the last reading and the delete.** It goes to whoever takes the label next, like any job queued after the delete.

### A re-run waiting in the AGC counts as queued

When a worker is lost, the AGC can wait up to 24 hours for the run to conclude, or 30 minutes for capacity, before it re-runs the job (`pendingRerunMaxWait`, [`pending_rerun.go`](../../cmd/agc/internal/provisioner/pending_rerun.go)).
GitHub counts nothing for that job meanwhile, so without condition 5 the AGC could release the name and then queue a job onto it.

- Each ledger entry records the scale-set name its job ran under.
  One written by an older AGC has none, and holds every name its set is retiring.
- At the deadline the AGC drops the old name's entries, and an Event names each run so that someone can re-run it.
- Once a name is released, a worker of that name lost later is not re-run either.

## The old name keeps its own listener while it drains

After a rename, one `RunnerSet` has two listeners: the live one, and one that drains the old name.
Today everything about a listener is keyed by `RunnerSet`, so five things have to be split:

- **Saved job state.** Each listener replaces the whole of `guards.json` in the set's guard ConfigMap, so two would erase each other.
  On a rename the AGC stops the old listener, moves that content to a key named for the old scale set and clears `guards.json` in one update, and then starts both.
  The recovery that reads in-flight jobs from this ConfigMap has to read every key.
  The live listener always owns `guards.json`, which is the only key an older AGC reads.
- **Worker capacity.** The live listener's advertised capacity drops by the number of jobs assigned to the old name.
  The old queue is finite and holds up the name, so it goes first.
- **Conditions and gauges.** A listener publishes a healthy baseline when it starts, which would overwrite the live listener's state.
  The draining one reports through the [retirement signals](#what-an-operator-sees) only.
- **Runner records.** The worker reaper removes a runner's record at GitHub only if the one listener it knows created the name (`deregisterScaleSetRunner`).
  It has to try both, or the old name's workers are never deregistered.
- **Shutdown.** The drain on SIGTERM has to stop both, inside the same 60-second grace period.
  It never waits for a queue to empty: the next AGC reads the entry and continues.

After a delete there is one listener and it stays.
The set keeps its normal reconcile until the drain ends, so worker pods are still reaped and disrupted jobs still recovered.
If its template or proxy is gone, the listener advertises no capacity: an empty queue still retires, and a non-empty one waits for the reference to return or for the deadline.

## The AGC deletes only a scale set it holds the session on

The AGC finds the scale set by the recorded `id`, checks that its name still matches, and deletes it by that `id` while its own session is open.
It then removes the entry or the finalizer.
A crash between those two steps repeats the delete.
What GitHub answers to a repeated delete by `id` is unmeasured, so the AGC looks the name up, and no scale set by that name counts as deleted.
Investigation J measured that lookup coming back empty right after a delete.

An entry with no `id` is released with no delete.
The AGC never learned which scale set it made, and one may exist if it stopped between creating it and recording it, so the Event says to check.

The session is what stops the AGC deleting a scale set someone else is using, such as Actions Runner Controller (ARC), a GAG install in another cluster, or a tenant in a collision that predates the admission guard.
If the session is refused with a 409, the AGC retries until the deadline and then releases without deleting.
It does not give up earlier, because a session leaked by a hard-killed AGC looks the same and how long GitHub keeps one is unmeasured.

**While the gateway reports `ScaleSetNameCollision=True`, the AGC still drains but does not delete, and treats `Cancel` as `Release`.** The scale set may be another tenant's too, and so may the jobs on it.
The condition covers every set of the gateway and does not say in a machine-readable way which name is shared, so a drain beside an unrelated collision also ends without a delete.
That leaves an empty scale set for the operator step, and never releases a name early.

**The listener must also survive losing its scale set.** On a 404 it re-creates the session on the `id` it started with, and retries that for as long as it runs (`handlePollError`).
If the scale set itself is gone, no retry can succeed.
It has to look the name up again and create the scale set if it is missing.
This lands first, because it bounds the damage of every wrong delete, an operator's included.
It is for the live listener only: to a draining one, a missing scale set means the work is done.

## A deadline ends a drain that cannot finish

A drain fails to finish in two ways.
A queued job may be one nothing can run, because its template is gone or the quota is zero.
Or workflows may still name the old label, so new jobs keep arriving.
The AGC knows no call that stops them.
A runner group that does not admit the repository did keep a job from being routed ([Investigation E](archive/q264-scale-set-protocol-phases.md)), but groups apply only to organization-wide sets, and moving a scale set with jobs already queued is unmeasured.

`RunnerSet.spec` gains an optional `scaleSetDrainTimeout`, a duration.
Unset means 24 hours, applied in the controller so that it can change later.
`"0s"` means do not wait.
It can be changed while a drain runs, on a set that is already `Terminating` too, until the record [lapses](#the-agc-acts-only-on-a-record-held-without-a-break).

Why 24 hours: GitHub documents [24 hours as the longest a job can stay queued](https://docs.github.com/en/actions/reference/limits) for self-hosted runners, so whatever was queued at the rename should have run or ended.
**That page does not mention scale sets, and the limit is not measured here for them.** It is also above the 12-hour default of `maxWorkerLifetime`, so a job running at the rename can finish.

### The set says what happens at the deadline

A second optional field, `scaleSetDrainTimeoutAction`, picks one of two actions:

| Value | At the deadline | What it leaves |
|---|---|---|
| `Release` (default) | Deletes the scale set, frees the name, and records a Warning Event with the counts last read | Jobs still queued can reach the next tenant to take the name |
| `Cancel` | Force-cancels the runs of the jobs still queued, then does the same | Nothing, unless a cancel fails or time runs out |

`Release` leaves the exposure every rename and delete has today, reduced to drains that failed and said so.
It is the default because `Cancel` cannot be undone, and it ends the whole run, jobs on other runners included.

The two are separate fields because they answer separate questions, and any deadline works with either action.
`"0s"` with `Cancel` cancels the queue at once.
**The action field exists only for `Cancel`.** The timeout alone already covers the other choices: `"0s"` releases now, and a long value holds.
It could therefore be left out and added in a later minor.
Like the deadline, unset is resolved in the controller, and the action can be changed while a drain runs.

**There is no choice of action when the namespace or the gateway is deleted.**

- **A set deleted with its namespace or gateway** is released at once, with no drain and no cancel.
- **A set that outlives its gateway** has its live name freed at once.
  An old name it was already draining stays reserved until the deadline, but nothing drains or cancels it unless the gateway comes back.

### How `Cancel` empties the queue

Only an assignment names a job's run, so the AGC has to be given each job before it can cancel it, one at a time where the set has one slot.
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

### A renamed set with no AGC still gives its old name up

A set that was renamed is not being deleted, so none of those cases reach it.
Its record [lapses](#the-agc-acts-only-on-a-record-held-without-a-break) 15 minutes after the deadline, which needs a start time.
The AGC writes `retiringSince` and `deadline`, and if it has not done so within five minutes of the GMC seeing the entry retire, the GMC writes them.
After the same wait it also moves a deadline earlier, by [the same rules](#the-deadline-is-recorded-not-worked-out), so `"0s"` also ends a retirement whose AGC is gone.
It never moves one later, so a longer timeout waits for an AGC.
The scale set stays at GitHub.
An AGC that comes back after that removes the entry and deletes nothing, because the name may be another tenant's by then.

### What the GMC is newly allowed to write

This grant is [not decided](#who-clears-a-stuck-runnerset).
The GMC only reads `RunnerSet`s today.
It needs `patch` on them for the finalizer, and on `runnersets/status` for the start time and deadline.
Both are cluster-wide grants, and `tenant-resource-guard` narrows them: it already refuses a GMC write to a `RunnerSet` outside a namespace marked as a tenant.
The build adds `runnersets/status` to that policy, and a rule that the GMC may change nothing else on a `RunnerSet`, may set the two times only where there are none, and may afterwards only move `deadline` earlier.
Inside a tenant namespace this adds no reach, because the GMC may already bind `agc-tenant-role`, which can update them, to a service account there.
A set stuck in a namespace that has lost its marker still has to be cleared by hand.

### Deleting a gateway does not wait for a drain

It kills running jobs today, and the GMC holds the AGC for at most 90 seconds while that happens.
For a set also being deleted, the AGC tries the scale-set delete once inside that time and releases.
The GMC's hold has to wait for those finalizers as well as for worker pods.
A set that is not being deleted keeps its entries.
Re-applying the gateway resumes a drain that was already running, with its clock still counting.

## A name its own gateway wants again stops retiring

If a live set of the same gateway has the name as its first label, the entry stops retiring and its scale set is kept.
The jobs belong to the same tenant, so nothing needs protecting, and refusing the change until the drain ended would hold up a tenant replacing one `RunnerSet` with another.

- **The same set is renamed back.** The draining listener stops, its saved state returns to `guards.json`, and a live listener starts on the kept scale set.
  The name it was briefly renamed to becomes the retiring one.
- **Another set of the gateway takes the name.** The AGC stops the draining listener first, because the scale set has one session, and then drops the old set's entry.
  If the old set is being deleted it is released, and its running jobs end with it as they do today.
- **The scale set was already deleted.** The listener creates a new one under the name, and jobs still queued reach it, as Investigation J measured.

A set in another gateway is refused even in the same namespace, because a different AGC serves it.

## An upgrade, rollback or restore mid-drain falls back to today's behaviour

| Event | Result |
|---|---|
| Upgrade | The new AGC records the live name on its first reconcile. A name given up before the upgrade was never recorded and still needs the operator step. |
| New controllers on the old CRDs | The API server drops the unknown field. The AGC sees its write come back without the entry and handles a rename as today. A delete still drains, on the default deadline, because its name is in the spec. If the AGC restarts during it, the `id` is lost and the set is released with no delete. |
| New GMC, old AGC | A delete releases at once, as today. The new GMC rules never fire early. |
| AGC rollback mid-drain | The old AGC does not know the field and its next status write erases it. A set being deleted is released at once. The old scale set stays, and the operator step applies. |
| GMC rollback mid-drain | Admission frees a renamed set's old name early, and the AGC still drains and deletes. **This breaks the [held-record rule](#the-agc-acts-only-on-a-record-held-without-a-break)**: another tenant can take the name while the AGC acts on it. |
| Restore with Velero | A drain in progress is lost: the old scale set stays, and the operator step applies. The live name is recorded again on the first reconcile. |
| Two AGCs during a rollout | The old one can erase entries until it exits, which frees the name. The new one does not write a retiring entry back, since the name may have been taken. That scale set stays, and the operator step applies. |

The rollback rows belong in the `v2.3.0` upgrade notes: finish or shorten drains before rolling back, the GMC above all.

## What an operator sees

- **`ScaleSetRetiring`**, a `RunnerSet` condition that is `True` while anything is retiring, shown as a `Retiring` column in `kubectl get runnersets`.
  Its reason says whether the drain is progressing, refused the session, or failing on credentials, and its message gives each name, its last counts and its deadline.
- **Events** when a retirement starts and when it ends.
- **`actions_gateway_scaleset_retiring`**, a gauge of entries being retired, and **`actions_gateway_scaleset_retired_total`**, a counter by `outcome`: `drained`, `cancelled`, `deadline`, `served_elsewhere`, `not_held`, `delete_failed`, `handed_over`.
  The GMC has its own counter for finalizers it released.

An alert on any outcome other than `drained`, `cancelled` or `handed_over` finds the scale sets that still need the operator step.

## What stays open

- **A set moved to a gateway on another org or repository** leaves its old scale set behind too, and the new gateway's credentials may not reach it.
  The entry holds the old name until the deadline, then releases it with an Event that points at the operator step.
- **A GMC rolled back during a drain** frees the old name while the AGC still acts on it.
  Finishing drains first avoids it, and nothing in the code can, because the older GMC does not read entries.
- **A gateway deleted while its sets remain** frees their live names at once, with any jobs still queued on them.
  That is today's behaviour, unchanged.
- **A name freed by any path other than `drained` or `cancelled`** can still pass on its queue.
- **A job queued after the delete** goes to whoever takes the label next, as any job does.
- **Moving an unpinned adoption into the default runner group** stays ruled out, for the reason in [05-security.md](../design/05-security.md#cross-tenant-job-acquisition-via-a-shared-scale-set-name).

## Measurements to take before the delete ships

Nothing here has been run.
These extend Investigation J's probe ([`ssdelete.go`](../../cmd/probe/ssdelete.go)) with a third arm, `drained`, against its existing fixture workflow.
It is [credential-gated](../development/testing.md) and needs the maintainer's go-ahead.

| Reading | If the answer is no |
|---|---|
| With a job queued and capacity zero, does a session refresh report `totalAvailableJobs` above zero? | The poll alone decides, and a set with no room may take one job it cannot run |
| Does GitHub refuse a second session while the first is open? The repository asserts it from upstream behaviour and has [not measured it](../design/05-security.md#cross-tenant-job-acquisition-via-a-shared-scale-set-name) | Holding the session no longer proves nobody else is serving. The zero counts and the re-creating listener are what remain |
| Does GitHub accept a delete while the caller's session is open? Investigation J deleted with none | The AGC closes the session and deletes at once, leaving a moment in which another client could adopt |
| Does a second delete of the same `id` return 404? | Nothing changes: the lookup by name decides |
| What happens to a running job when its scale set is deleted at the deadline? | If GitHub ends the job, the deadline has to say so |

GitHub Enterprise Server offers queued jobs for claiming instead of assigning them.
Every reading above is unmeasured there.

## Two choices wait for the maintainer

Neither is needed before the third build step.
Everything here was read from the charts and the code, and none of it was built or tried on a cluster.

### Who clears a stuck `RunnerSet`

A deleted `RunnerSet` hangs when the AGC that should remove its finalizer is gone.
There are three ways to clear one without a person:

- **A.
  The GMC**, with the grant [described above](#what-the-gmc-is-newly-allowed-to-write).
- **B.
  A standalone cleanup controller**, with its own service account holding only that grant.
- **C.
  No new writer.** While a gateway is being deleted, its AGC removes the finalizer from every set of that gateway, and the GMC waits for that as it already waits for worker pods.

| What happened | Today | A or B | C |
|---|---|---|---|
| The gateway was deleted along with its sets | Can hang | Cleared | Cleared |
| A set was deleted after its gateway was gone | Hangs | Cleared | Cleared, since its finalizer went with the gateway |
| The namespace was deleted first | Hangs | Cleared | **By hand** |
| The AGC cannot start | Hangs | Cleared after the deadline | **By hand** |
| A set was renamed while its AGC was down | Name freed at once | Name freed after the deadline | Name held until the AGC returns or the gateway is deleted |

C cannot cover a deleted namespace.
Kubernetes removes the AGC's role and pod at the same time as everything else there, and the GMC cannot make it wait.

**What the grant would add for an attacker who controls the GMC: very little in a tenant namespace, because the GMC can already become the AGC there.** It may create a Deployment that runs as the AGC's service account with an image of its choosing, and bind that account to `agc-tenant-role`, which can already edit every `RunnerSet` in the namespace.
[05-security.md](../design/05-security.md#gmc-privilege-escalation-blast-radius-and-compensating-controls) already records this.

| | What a compromised GMC could do to a `RunnerSet` |
|---|---|
| Today | Anything, in a tenant namespace, by starting a pod as the AGC. The pod and its Deployment are visible |
| The grant alone | The same, in one API call and with no pod: rename a set, or let it accept fork pull requests |
| The grant with the admission rule | Remove this finalizer from a set already being deleted, set the two times once, and move `deadline` earlier. It could free a name early with jobs still queued, cut a drain short, or, by setting a far-off first deadline, hold an old name too long. It could also set first times on an entry whose gateway is gone, which makes a freed name count as held again. It could not revive an entry whose deadline has lapsed, since that needs a later one |

The admission rule is what makes the grant narrow, and it is not written yet.
Without its limits on the two times, a compromised GMC could revive any lapsed record.
An AGC acting on a revived record could delete a scale set the next tenant uses.
An install that turns the chart's policies off (`admissionPolicy.enabled=false`) would have the bare grant, in every namespace.

| | Security | Cost to ship |
|---|---|---|
| A | A direct write for the most privileged component, held to the last row above | The rule, and two role files |
| B | The GMC gains nothing. The same rule is still needed, since the new account could otherwise edit every `RunnerSet`. It separates less than it seems to, while the GMC can still become the AGC | A new image to build, sign and describe in an SBOM, a fifth digest for [Q1354](../queue/Q1354.md), chart wiring, and one more pod always running. Running the GMC's image in a second mode avoids the image and the digest, not the pod |
| C | No new grant | A change to the AGC's and the GMC's gateway teardown |

**On scope:** the GMC already reads every `RunnerSet`, tears down gateways and waits for their pods, so A extends a job it has.

**Proposed: C, and A for the two cases C leaves by hand.** C is worth building whatever is decided about A. With C, the AGC also marks the entries that are retiring before its gateway goes, so that step no longer needs the GMC.
C alone is a reasonable stop if a deleted namespace can stay a manual step.
B earns its cost only if the GMC first loses the ability to run as the AGC.

### Where the record of a name lives

The record is a ledger the controllers keep of the scale-set names they use.
It is not a claim in the sense of a `PersistentVolumeClaim`: nobody asks for a name through it, and nothing binds to it.
Wherever it lives, an operator never has to create, edit or bind one.

**It does not need a CRD.
A ConfigMap would work, and where the ConfigMap lives matters more than its kind.** GAG already keeps ledgers in both places: the AGC has [three per `RunnerSet`](../design/05-security.md#recovery-state-in-the-tenant-namespace-is-trusted-on-read) in the tenant's namespace, and the GMC has [one of GitHub's address ranges](../../cmd/gmc/internal/controller/ipranges_store.go) in its own.

| | `RunnerSet.status` | A ConfigMap beside the set | A ConfigMap in the GMC's namespace |
|---|---|---|---|
| Who writes it | The AGC | The AGC | The GMC, since no AGC can write there |
| How admission reads it | With the sets it already lists | One more uncached list on each check. The GMC may already list ConfigMaps | One read in its own namespace |
| Who else could change it | Anyone who can act as the AGC, which includes Kubernetes' built-in `edit` role | The same, and anyone with a narrower role that may edit ConfigMaps | Only someone with access to the GMC's namespace |
| When the set is deleted | It goes with the set | The same, if the set owns it, as with the other three | It stays until the GMC removes it, so the set need not wait |
| When the namespace is deleted | It goes too, and the name is freed | The same | It stays, and the GMC has to free the name |
| After a Velero restore | Dropped | The data returns, but does not count | Outside a tenant's backup |
| What an operator sees | A `Retiring` column in `kubectl get runnersets` | One more ConfigMap for each set, with the names as JSON inside | One ConfigMap listing every tenant's names |
| New permissions | None to record a name | None | None for the GMC. Each AGC needs a way to learn that its name is recorded |

**Tampering barely separates `status` from a ConfigMap beside the set.** Someone who can change the record, in either place, could:

- **Free a name early**, so queued jobs reach the next tenant.
- **Hold a name another tenant wants**, by writing an entry for it with a far-off deadline.
  Whoever fixes [Q1379](../queue/Q1379.md), which is about holding names this way through a `RunnerSet`, has to cover this too.
- **Revive a lapsed entry**, so the AGC acts on a scale set the next tenant uses.

Kubernetes' built-in `edit` role can do this in both places.
It covers ConfigMaps directly, and it [can run a pod as any service account in the namespace](https://kubernetes.io/docs/reference/access-authn-authz/rbac/#user-facing-roles), the AGC's included, which may write `RunnerSet` status.
The difference is a narrower custom role, one that may edit ConfigMaps but not run pods, read Secrets or act as a service account.
It can change the ConfigMap and not `status`.
An admission policy that lets only the AGC and the GMC write these ConfigMaps would stop that role, and nothing stronger.

**A ConfigMap beside the set has two points in its favour.** It keeps to [the API rule](#why-status-given-the-rule-against-it) that `status` breaks.
The GMC may already write it, so choosing it would remove one of the two grants [asked for above](#what-the-gmc-is-newly-allowed-to-write), leaving the one for the finalizer.
That also gives up a limit: a policy can check that one `status` field only moves earlier, and cannot sensibly check a time inside JSON.

**A ConfigMap in the GMC's namespace is the safest from tampering and the most work.** An AGC must know its name is recorded before it registers a scale set, so it would have to wait for the GMC and hear back through `status` or a new permission.
A new set could then not start while the GMC is down.

A CRD adds to either ConfigMap a typed schema and a readable `kubectl get` list with the state and the deadline.
It costs a new API to support, a permission to write it, and cleanup code.
A cluster-wide one written by the AGCs would also let one compromised AGC free or block another tenant's names.

No option carries a drain through a Velero restore.
[Velero drops `status` unless told otherwise](https://velero.io/docs/main/restore-reference/).
A restored ConfigMap names a gateway and a set by [UIDs that no longer exist](../operations/velero-backup-restore.md), and the held test refuses it on purpose, because the name may have changed hands since the backup.
A live name is recorded again in every case.
No restore was tried.

**Proposed: status, by a small margin over a ConfigMap beside the set.** Admission already reads it, it adds no object to look after, and an operator sees it in `kubectl get runnersets`.
The ConfigMap is a sound choice too, and the better one if keeping to the API rule matters more than those three.

#### Is there only one reader and one writer?

A ConfigMap has no separate `spec` and `status`, which matters less if one component does all the reading and writing.
**Here there is one writer or two, depending on [the other choice](#who-clears-a-stuck-runnerset), and always two readers.**

| Component | Writes the record | Reads the record |
|---|---|---|
| The AGC | Always: the name before it registers a scale set, then the `id`, the two times, and the removal | To resume after a restart, and before it drains, cancels or deletes |
| The GMC's admission check | Never | On each write that takes a name, to a `RunnerSet` or an `ActionsGateway` |
| The GMC's controller | Only if the GMC is given the grant: the two times, when no AGC has written them | Always: its name-collision report uses the same inventory, and has to leave retiring entries out |

So with option C alone the AGC is the only writer, and the GMC only reads.

**What the missing split costs is small, because nothing in the record is a request.** Everything an operator asks for, the label, the timeout and the action at the deadline, is already in `RunnerSet.spec`.
The record holds only what the controllers did and when, so a ConfigMap would not mix the two.
The split also gives `status` its own write permission, which keeps out only the narrower role described above.

**A second writer needs care in either place.** Kubernetes refuses an update made from an out-of-date copy, so neither writer can silently overwrite the other if both read the record again and change only their own fields.
That protects an update, but not every patch: a merge patch replaces a whole list, and is checked against a stale copy only if it carries the `resourceVersion`.
The GMC's `patch` therefore has to carry it, or use server-side apply.
The AGC's existing ledger code would not do: `Save` ([`scaleset_guards.go`](../../cmd/agc/internal/controller/scaleset_guards.go)) replaces the whole content from memory, so it would erase a time the GMC had written.

**No design found here has one component doing both.** The GMC has to read the record to refuse a name, and only the AGC knows when the scale set is registered, empty and deleted.
The GMC could be the only writer, and the only reader:

- **It would write from its controller, not at admission.** Its webhooks are declared to have no side effects, and a request they allow can still be refused later, which would leave a record of a name nobody took.
- **The AGC would still need to hear and answer.** It has to learn that its name is recorded and when the deadline falls, and to report that a drain has finished.
  Those messages need a place of their own, most likely `RunnerSet.status`, so the ledger gets simpler and the two controllers get a protocol between them.

This test does not rule out a ConfigMap beside the set, least of all with option C alone.

## The build

Each step can merge on its own, and nothing is deleted before the last.

1. The listener re-creates a scale set that has gone missing.
2. The probe arm, and its readings recorded here.
3. The status list, written by the AGC, and the admission check that reads it.
   A different answer on [where the record lives](#where-the-record-of-a-name-lives) changes this step.
4. The gateway teardown that removes finalizers.
   Today the AGC adds a missing finalizer before it checks whether the gateway is terminating, so those two have to swap or it would put each one back.
   Also, if the grant is approved, the GMC's finalizer release, start time and deadline, with its two `patch` grants in both role files and the narrowed guard policy.
5. The draining listener, the empty-queue signal, the two spec fields, and the delete.
   `Cancel` can follow separately.

Each behaviour needs a test that fails without it.
The ones easy to miss:

- a rename stored while no AGC runs still refuses the name to another tenant
- a restart mid-drain keeps the original deadline
- a 409 never leads to a delete
- a rename back during the delete call ends with a working listener
- a namespace deleted with no AGC running finishes
- a run cancelled at the deadline is not re-run by disruption recovery
- a collision on one set of a gateway does not release another set's old name early
- a set moved to another organization with its label unchanged keeps the old name reserved
- a set renamed while no AGC runs gives its old name up after the deadline
- the guard policy refuses a GMC write that moves a deadline later, or changes anything else on a `RunnerSet`
- raising the timeout, or removing a short one, does not revive a lapsed record
- `"0s"` set mid-drain keeps the name reserved until the AGC has cancelled or deleted
- `"0s"` set on a stuck set with no AGC releases it within about 20 minutes
- repeated reconciles after `"0s"` do not keep moving the deadline
- deleting a set does not restart the clock of an entry already retiring
- a gateway deleted, its set renamed, and the gateway re-created: the AGC leaves the old name alone, taken by another tenant or not
- the same with the gateway re-created on another organization, and no rename
- a set re-created by a restore, with its status, does not resume an old drain
- a drain in progress resumes when its gateway is deleted and re-applied before the deadline
- a waiting re-run holds the name, and none is made after the release

### Docs that change with the build

- [05-security.md](../design/05-security.md#cross-tenant-job-acquisition-via-a-shared-scale-set-name): the open residual shrinks to [What stays open](#what-stays-open), and the reasoning on this page about records, sessions and the deadline moves there.
- [security-operations.md](../operations/security-operations.md#retire-a-scale-set-when-its-runner-set-is-renamed-or-deleted): the manual step stops being routine and covers only names given up before the upgrade and retirements that ended without a delete.
- [02-architecture.md](../design/02-architecture.md): the second listener and the split of `guards.json`.
- [troubleshooting.md](../operations/troubleshooting.md#tenant-namespace-stuck-terminating-on-agentpool-cleanup-finalizers) and [the v1 migration guide](../operations/migration-v1-to-v2.md#teardown-order-is-load-bearing-never-delete-the-namespace-first): the namespace no longer hangs, and a set can sit `Terminating` while it drains.
- [migration-from-arc.md](../operations/migration-from-arc.md#rollback): deleting a `RunnerSet` that took over ARC's scale set now deletes that scale set.
  Whether ARC re-creates it is unmeasured.
- The metrics, alerting and API references, and the `v2.3.0` upgrade notes.
