# Q1344: Drain, then delete, the scale set a rename or delete leaves behind

**Status:** designed, not built.
[Q1344](../queue/Q1344.md) builds it for `v2.3.0`.
Decided on 2026-12-27: the [24-hour deadline and the choice of action at it](#a-deadline-ends-a-drain-that-cannot-finish), and [who clears a stuck `RunnerSet`](#who-clears-a-stuck-runnerset).
[Where the record of a name lives](#where-the-record-of-a-name-lives) is proposed and waits for the maintainer.
Statements about GAG's code were read at `c328e71ab` on 2026-12-27.
Statements about GitHub cite a measurement or say there is none.

When a `RunnerSet` gives up a scale-set name, the Actions Gateway Controller (AGC) will keep serving that name until its queue is empty, delete the scale set at GitHub, and only then let another tenant take the name.
This page calls that *retiring* the scale set.
A set gives up a name when its first `runnerLabel` changes or when the `RunnerSet` is deleted.

[Investigation J](q1344-scaleset-delete.md) is why the order matters: GitHub deletes a scale set that still has a queued job, the job stays queued, and the next scale set of that name receives it.

## The five answers

| Question | Answer |
|---|---|
| Where is the name recorded? | Proposed: in `RunnerSet.status`, by the AGC, before the scale set is registered, so a rename never opens a gap. On a delete, the finalizer keeps the object and its record. [Other places are compared below](#where-the-record-of-a-name-lives). |
| What says the queue is empty? | Two zero readings of GitHub's queued and assigned counts, with one unanswered poll between them that offered a free slot, and no re-run of the old name's jobs waiting in the AGC. |
| What ends a drain that cannot finish? | A deadline, 24 hours by default. The AGC then deletes the scale set, frees the name and reports the jobs left behind. A set can ask for those jobs to be cancelled first. |
| What if GitHub never answers the delete? | The AGC retries for 10 minutes past the deadline and then releases. Deleting a gateway clears its sets first. If no AGC can run, or the namespace was deleted first, [a person clears the set](#two-cases-stay-manual). |
| What about a rename back, an upgrade or a rollback? | A name its own gateway wants again stops retiring and keeps its scale set. A rollback falls back to today's behaviour. |

## What the code does today

The Gateway Manager Controller (GMC) runs admission and tears gateways down; each gateway has its own AGC.

- A rename stops the old listener and starts one on the new name in the same reconcile (`ensureScaleSetListener`, [`runnerset_scaleset.go`](../../cmd/agc/internal/controller/runnerset_scaleset.go)).
  The old name survives only in that listener's in-memory handle.
- A delete stops the listener and removes the finalizer `actions-gateway.com/agentpool-cleanup` at once (`reconcileDelete`, [`runnerset_controller.go`](../../cmd/agc/internal/controller/runnerset_controller.go)).
  The worker pods are owned by the `RunnerSet`, so jobs still running die with it.
- Admission counts the name of every stored `RunnerSet` as taken, one being deleted included, and reads only the first label in its spec (`Of`, [`scalesetscope.go`](../../cmd/gmc/internal/scalesetscope/scalesetscope.go)).
- A set whose gateway is not stored has no GitHub scope, so deleting a gateway also frees its sets' names for other tenants.
- If the AGC goes first, nothing removes the finalizer.
  The set, and its namespace, stay `Terminating` until someone [clears it by hand](../operations/troubleshooting.md#tenant-namespace-stuck-terminating-on-agentpool-cleanup-finalizers).

## The name is recorded before it is needed

`RunnerSet.status` gains one optional list, keyed by `name` and `gitHubURL` together, that only the AGC writes:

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
That write has to succeed before the AGC goes on, unlike its other status writes, which let a conflict pass and wait for the next reconcile.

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
Admission and the AGC apply the same test:

| Entry | Held while |
|---|---|
| No `retiringSince` | The gateway with its `gatewayUID` is still stored |
| Has `retiringSince` | Its recorded `deadline` is less than 15 minutes past |

An entry that is not held reserves nothing at admission, is never marked `retiringSince`, and is removed by the next AGC to see it, which does nothing at GitHub.
No later change can make it held again:

- **A gateway deleted and re-created** has a new UID, so an entry from before the deletion stays broken even if the set was renamed in between.
- **A drain in progress when its gateway is deleted** carries on, because the AGC marks every held entry that is already retiring [before the gateway goes](#deleting-a-gateway-clears-its-sets-first).
  An entry it missed counts as broken, so a mistake there leaves a scale set behind and deletes nothing.
- **A set restored by a tool that re-creates objects**, such as Velero, has a new UID, so any entry restored with it is broken.
  Restoring etcd keeps UIDs and status, so a drain resumes from the snapshot, but every other set's records go back to the same moment with it.
- **A live name wanted again** gets a new record.
  Admission checks it against everyone else's, and the AGC writes a new entry for it.
- **A lapsed entry** stays lapsed, because its `deadline` is never rewritten.
- **An entry that was erased** is not written back from memory, because the name was free in between.
  The AGC records only the live name again.

### A running drain keeps checking its record

An entry can be erased while its drain is running, by an older AGC during a rollout or by someone who can write the status.
Admission then frees the name, and a listener that never looked again would go on taking jobs, the next tenant's included.

So the draining listener reads the stored entry, not its cached copy, before each poll, before it starts a worker or cancels a run, and before it deletes the scale set.
If the entry is gone or no longer held, or the read fails, it takes nothing more; once the entry is known to be gone it closes its session for good.
That is one extra read for each poll.

**What remains is one poll.** A job that arrives on a poll already waiting when the entry is erased is assigned to this AGC, which does not start it.
What GitHub does with that job once the session closes is unmeasured.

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

Admission already lists every `RunnerSet`.
It will also count each held entry as a taken name, scoped by the entry's own `gitHubURL`, so a retiring name stays reserved after the gateway is deleted.
The live name does not: it is freed with its gateway, as it is today.
Four rules differ from a name in the spec:

- **It refuses only a write that newly takes the name.** An update that keeps its label and gateway ignores retiring names, so an entry cannot freeze another tenant's existing set.
- **It does not refuse the same gateway.** A set may take a name that another set of its gateway is retiring, or that a set of its gateway being deleted still holds.
  [Handing a name over](#a-name-its-own-gateway-wants-again-stops-retiring) covers what follows.
- **It does not raise `ScaleSetNameCollision`.** A retiring name is freed without anyone acting on it.
  The report that sets that condition keeps reading specs alone.
- **It lapses 15 minutes after its deadline**, by the test above, so a name is freed even if nothing is running to remove it.

The refusal says the name is being retired and when the deadline falls.
It withholds a holder in another namespace, as [the existing message does](../../cmd/gmc/internal/webhook/v2/scaleset_scope.go).

### Status is an ordinary place for this

The AGC reconciles a `RunnerSet`, and the entry says which scale set it last applied for it.
Kubernetes' own conventions allow that: status [may hold the results of allocations](https://github.com/kubernetes/community/blob/master/contributors/devel/sig-architecture/api-conventions.md#spec-and-status) made in response to the spec.
An earlier draft of this page called it an exception to [GAG's API rule](../development/api-review.md#status-reports-it-does-not-control), which says never to rest a spec decision on a value only status carries.
That was too broad:

- **The AGC reading back its own record is ordinary.** It decides nothing about a spec.
- **Admission refusing a name because of an entry is what the rule's words cover.** The GMC already does something close: it holds a gateway's deletion on the job counts in `RunnerSet.status` (`undrainedRunnerSets`, [`actionsgateway_v2_controller.go`](../../cmd/gmc/internal/controller/actionsgateway_v2_controller.go)).

What the rule guards against is status being lost, and that risk is real here.
Nothing GAG reads at GitHub names a scale set's owner (the fields it decodes are in [`types.go`](../../scaleset/types.go)), so an erased entry cannot be rebuilt.
**Losing one falls back to today's behaviour**: the name is free and the scale set is left behind.
The build words the rule to allow a record whose loss fails that way.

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

Setting it on a `Terminating` set needs an admission change.
An update to a set being deleted skips the platform checks only when its spec is unchanged (`DeletionOnlyUpdate`, [`validation.go`](../../cmd/gmc/internal/webhook/validation/validation.go)), so a priority class removed from the allowlist would block the edit.
That exemption, and the matching one in the `priorityclass-allowlist-guard` policy, have to accept a change to these two fields alone.

**A foreground delete still kills running jobs at once**, an Argo CD prune included, because the set owns its worker pods.
It also removes the set's other ConfigMaps, so a re-run waiting in the failure ledger is lost.
**Measured 2026-12-27 on a local Kubernetes 1.36.1 cluster**, with ConfigMaps standing in for the set and for what it owns: 20 seconds after a foreground delete, the owned object was gone while its owner still waited on a finalizer.
After a background delete both were still there.
Jobs still queued should still drain, which the build has to test: an object created under the owner after the foreground delete was still there 20 seconds later.
To let running jobs finish, delete in the background, which is `kubectl`'s default, or set Argo CD's `PrunePropagationPolicy=background`.

## A delete GitHub never answers still releases the object

While an AGC runs, it retries a failed drain or delete with backoff and reports why.
Ten minutes past the deadline it stops trying and releases.
Only the AGC releases: the GMC gets no new permission, and still only reads `RunnerSet`s.

### Deleting a gateway clears its sets first

The GMC already keeps the AGC alive for up to 90 seconds after a gateway is deleted, while the AGC removes worker pods.
In that time the AGC will also, for every set of that gateway:

1. Write `retiringSince` and `deadline` on each entry that is already retiring, so that drain can resume if the gateway comes back.
2. If the set is being deleted too, try the scale-set delete once.
3. Remove the set's finalizer.

The GMC waits for those finalizers as it waits for the pods, inside the same 90 seconds.
A set that is not being deleted loses its finalizer too, so deleting it later does not hang.
Re-applying the gateway makes its AGC put the finalizer back and resume a drain that was already running, with its clock still counting.

Deleting a gateway kills running jobs today, and still will: it does not wait for a drain.

### Two cases stay manual

In both, the set stays `Terminating` until a person removes its finalizer, as today.

**Removing the finalizer frees the name, so deal with the old scale set first.** Otherwise the next tenant to take the name gets the jobs still queued on it.
[The operator step](../operations/security-operations.md#retire-a-scale-set-when-its-runner-set-is-renamed-or-deleted) drains and deletes it by hand.

| Case | What an operator does |
|---|---|
| **The AGC cannot start**, for example because its credential Secret is gone | Fix the AGC, and it finishes the drain and clears the set. If it cannot be fixed, retire each scale set in the set's `status.scaleSets`, then remove the finalizer |
| **The namespace was deleted before its gateway** | Nothing can start there again. Retire each scale set in the stuck set's `status.scaleSets`, then remove the finalizer |

In the second case the live names are free as soon as the gateway is gone, as they are today, so the operator step may come too late.
Deleting the gateway first and the namespace last avoids it.
The commands are in [the teardown-order section](../operations/migration-v1-to-v2.md#teardown-order-is-load-bearing-never-delete-the-namespace-first).

A gateway deleted while its AGC is down ends in the first case: the GMC stops waiting after 90 seconds, and the finalizers stay.
Re-creating the gateway gets those sets cleared, but its AGC deletes nothing at GitHub, because the records no longer count.

### A renamed set with no AGC keeps its old name reserved

Such a set is not stuck, but no other tenant can take the name it gave up.

- **If the AGC had already started the clock**, the record [lapses](#the-agc-acts-only-on-a-record-held-without-a-break) 15 minutes after the deadline, with nothing running.
- **If it had not**, the name stays reserved until an AGC returns or the gateway is deleted.
  Today it is freed at once, with its queued jobs.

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
| New GMC, old AGC | A delete releases at once, as today. Deleting a gateway takes the full 90 seconds, because the old AGC does not remove finalizers. |
| AGC rollback mid-drain | The old AGC does not know the field and its next status write erases it. A set being deleted is released at once. The old scale set stays, and the operator step applies. |
| GMC rollback mid-drain | Admission frees a renamed set's old name early, and the AGC still drains and deletes. **This breaks the [held-record rule](#the-agc-acts-only-on-a-record-held-without-a-break)**: another tenant can take the name while the AGC acts on it. |
| Restore with Velero | A drain in progress is lost: the old scale set stays, and the operator step applies. The live name is recorded again on the first reconcile. |
| Two AGCs during a rollout | The old one can erase entries until it exits, which frees the name. The new one does not write a retiring entry back, since the name may have been taken. That scale set stays, and the operator step applies. |

The rollback rows belong in the `v2.3.0` upgrade notes: finish or shorten drains before rolling back, the GMC above all.

## What an operator sees

- **`ScaleSetRetiring`**, a `RunnerSet` condition that is `True` while anything is retiring, shown as a `Retiring` column in `kubectl get runnersets`.
  Its reason says whether the drain is progressing, refused the session, or failing on credentials, and its message gives each name, its last counts and its deadline.
  While no AGC runs it is out of date: it misses a rename, and stays `True` after a record has lapsed.
  The deadline in the message is a date and time, so a reader can see it has passed.
- **Events** when a retirement starts and when it ends.
- **`actions_gateway_scaleset_retiring`**, a gauge of entries being retired, and **`actions_gateway_scaleset_retired_total`**, a counter by `outcome`: `drained`, `cancelled`, `deadline`, `served_elsewhere`, `not_held`, `delete_failed`, `handed_over`.

An alert on any outcome other than `drained`, `cancelled` or `handed_over` finds the scale sets that still need the operator step.

## What stays open

- **A set moved to a gateway on another org or repository** leaves its old scale set behind too, and the new gateway's credentials may not reach it.
  The entry holds the old name until the deadline, then releases it with an Event that points at the operator step.
- **A GMC rolled back during a drain** frees the old name while the AGC still acts on it.
  Finishing drains first avoids it, and nothing in the code can, because the older GMC does not read entries.
- **[The two manual cases](#two-cases-stay-manual)** still need a person.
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

## Who clears a set, and where the record lives

Everything here was read from the charts and the code, except where it says measured.

### Who clears a stuck `RunnerSet`

**Decided 2026-12-27: the AGC, while its gateway is being deleted, and nothing else.** A deleted `RunnerSet` hangs when the AGC that should remove its finalizer is gone.

| What happened | Today | As decided |
|---|---|---|
| The gateway was deleted along with its sets | Can hang | Cleared |
| A set was deleted after its gateway was gone | Hangs | Cleared, since its finalizer went with the gateway |
| The namespace was deleted first | Hangs | [By hand](#two-cases-stay-manual) |
| The AGC cannot start | Hangs | [By hand](#two-cases-stay-manual) |

The two cases left by hand would each need a component outside the namespace that may write to every tenant's `RunnerSet`s.

- **The GMC** would need `patch` on `RunnerSet`s in every namespace, kept narrow only by an admission rule that an install can turn off.
- **A standalone controller** would need the same permission and the same rule, plus an image to build and sign and one more pod always running.

Kubernetes removes the AGC's role and pod along with everything else in a deleted namespace, and nothing in the cluster can make it wait for the AGC.

### Where the record of a name lives

**Proposed: `RunnerSet.status`, written by the AGC.** The component that applies a spec records in that object's status what it last applied.
Here that is the AGC, because a scale set's name comes from a `RunnerSet`, and the AGC is what reconciles one.

| | `ActionsGateway.status`, by the GMC | `RunnerSet.status`, by the AGC | A ConfigMap, copied to `status`, by the AGC |
|---|---|---|---|
| Works alone | **No**: [it needs the AGC to report back](#why-the-gateways-status-does-not-work) | Yes | Yes |
| One writer | Yes, but not the one that acts | Yes | Yes, of two objects |
| Mixes what was asked with what was done | No | No | No, since the ConfigMap holds only what was done |
| What an operator sees | Names on the gateway, away from the set that is draining | The drain, on the set itself | The same column. The ConfigMap wins if they differ |
| Who in the tenant's namespace can change it | Nobody directly: the AGC may only read gateways. Its reports could still be forged | Anyone who can act as the AGC, which the built-in `edit` role can | The same, and a role that may only edit ConfigMaps, unless a new policy stops it |
| After a Velero restore | Gone, and the drain with it | The same | The data returns but does not count, so the same |
| Set deleted | Stays | Stays until the finalizer goes | Stays only if the set does not own it |
| Gateway deleted | **Gone, so names still draining are freed** | Stays | Stays |
| An older version running | An older GMC erases it | An older AGC erases it | **Stays** |
| New to build | A way for the AGC to report, and to wait for the GMC | The list | The ConfigMap, a cluster-wide list at each admission check, `delete` on ConfigMaps for the AGC, and the policy |

#### Why the gateway's status does not work

The principle is right, and for the AGC's own pod it would be the place: the GMC builds that pod from the gateway.
But the name being given up is a scale set's, not the AGC's.

- **The GMC can miss a rename.** It does not apply the name, so it would have to copy every set's current name all the time.
  A watch delivers the latest state and not every step, so the AGC can register a name that is changed again before the GMC records it.
  Closing that means the AGC waits for the GMC before it registers anything, and a new set then cannot start while the GMC is down.
- **The webhook cannot fill the gap.** It sees the old name on an update, but it is declared to have no side effects, and a change it allows can still be refused later.
  It is not called for a delete.
- **The GMC cannot tell when a drain is over.** Only the AGC talks to GitHub, and it may not write to a gateway.
  It would report through `RunnerSet.status` or a new permission, so the record would end up in two places.
- **The record goes when the gateway does.** A name still draining would then be free, with its jobs queued.

It has two real advantages: the GMC already has every permission it needs, and a tenant cannot edit the record.
It also survives the `RunnerSet`, but that gains nothing, because a drain runs worker pods from the set's spec and needs the set to stay.

#### What the ConfigMap would add

It works, and it gains one thing over `RunnerSet.status`: an older AGC cannot erase it, so a drain survives a rollback.
Losing it there costs what a loss always does, today's behaviour.
Against that:

- **It needs a policy.** A role that may edit ConfigMaps, but not run pods or read Secrets, could point the AGC at any scale set the tenant's GitHub App can reach, another tenant's included.
  An install with the chart's policies off (`admissionPolicy.enabled=false`) would be open to that.
- **The set must not own it.** [A foreground delete](#what-a-slower-delete-means-for-an-operator) would remove it while the set still drains, so the AGC has to delete it and needs that permission.
  GAG's other ConfigMaps are owned by their set.
- **That policy would refuse a Velero restore of it**, since Velero creates objects as its own account.
  The ConfigMap would have to be labelled out of backups, or every tenant restore would report errors.
- **The controllers have to handle malformed content**, which the API server refuses in `status`.
- **Admission reads one more list**, of ConfigMaps across the cluster.
  Its cost is unmeasured.

#### Tampering with `RunnerSet.status`

Someone who can write it could free a name early, hold a name another tenant wants with a far-off deadline, or point the AGC at a scale set another tenant uses.
That takes write access to `runnersets/status`, or the ability to [run a pod as the AGC](https://kubernetes.io/docs/reference/access-authn-authz/rbac/#user-facing-roles), which the built-in `edit` role has.
Whoever can do the second already holds the AGC's GitHub credentials, so the last of the three gains them nothing.
[Q1379](../queue/Q1379.md) is about holding names through a `RunnerSet`, and its fix has to cover entries too.

Three more places were ruled out:

- **A ConfigMap in the GMC's namespace** has the gateway status' problem: each AGC would have to wait for the GMC and report back.
- **A CRD of its own** adds an API to support and a permission to write it, for a list the set can carry itself.
- **An annotation** can be removed by anyone who can edit the set, and `kubectl replace` drops it.

Forbidding the rename is not open either: a minor release may not tighten validation on a shipped field.

## The build

Each step can merge on its own, and nothing is deleted before the last.

1. The listener re-creates a scale set that has gone missing.
2. The probe arm, and its readings recorded here.
3. The status list, written by the AGC, the admission check that reads it, the condition that shows it, and the reworded API rule.
   A different answer on [where the record lives](#where-the-record-of-a-name-lives) changes this step.
   [Q1379](../queue/Q1379.md) gains a line saying that a forged entry can hold a name too.
4. The gateway teardown that removes finalizers.
   Today the AGC adds a missing finalizer before it checks whether the gateway is terminating, so those two have to swap or it would put each one back.
   The GMC's wait has to skip a namespace that is being deleted, as its wait for pods does.
5. The draining listener, the empty-queue signal, the two spec fields, and the delete.
   `Cancel` can follow separately.

Each behaviour needs a test that fails without it.
The ones easy to miss:

- a rename stored while no AGC runs still refuses the name to another tenant
- a restart mid-drain keeps the original deadline
- a 409 never leads to a delete
- a rename back during the delete call ends with a working listener
- a gateway deleted with its sets finishes, and leaves no finalizer on a set that was kept
- after a foreground delete of a set, its queued jobs still get workers
- an entry that could not be written stops the AGC registering the scale set
- an erased entry brings no old name back
- an entry erased mid-drain: the draining listener takes no further job, starts no worker, and deletes nothing
- a run cancelled at the deadline is not re-run by disruption recovery
- a collision on one set of a gateway does not release another set's old name early
- a set moved to another organization with its label unchanged keeps the old name reserved
- a set whose AGC stopped mid-drain gives its old name up 15 minutes after the deadline
- raising the timeout, or removing a short one, does not revive a lapsed record
- `"0s"` set mid-drain keeps the name reserved until the AGC has cancelled or deleted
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
- [troubleshooting.md](../operations/troubleshooting.md#tenant-namespace-stuck-terminating-on-agentpool-cleanup-finalizers) and [the v1 migration guide](../operations/migration-v1-to-v2.md#teardown-order-is-load-bearing-never-delete-the-namespace-first): a gateway delete clears its sets, the two manual cases and their order, a set that sits `Terminating` while it drains, and a `Retiring` column that is out of date while the AGC is down.
- [migration-from-arc.md](../operations/migration-from-arc.md#rollback): deleting a `RunnerSet` that took over ARC's scale set now deletes that scale set.
  Whether ARC re-creates it is unmeasured.
- The metrics, alerting and API references, and the `v2.3.0` upgrade notes.
