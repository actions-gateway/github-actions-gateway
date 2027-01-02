# Q1344: Drain, then delete, the scale set a rename or delete leaves behind

**Status:** ⓘ built for `v2.3.0`, and kept as the record of the design.
Where the build differs from the design, [What changed in the build](#what-changed-in-the-build) says so and why.
Decided on 2026-12-27: the [24-hour deadline and the choice of action at it](#a-deadline-ends-a-drain-that-cannot-finish), [who clears a stuck `RunnerSet`](#who-clears-a-stuck-runnerset), [where the record of a name lives](#where-the-record-of-a-name-lives), and [who may change it](#who-may-change-the-record).
Statements about what GAG's code "does today" were read at `c328e71ab` on 2026-12-27, before the build.
Statements about GitHub cite a measurement or say there is none.

When a `RunnerSet` gives up a scale-set name, the Actions Gateway Controller (AGC) keeps serving that name until its queue is empty, deletes the scale set at GitHub, and only then lets another tenant take the name.
This page calls that *retiring* the scale set.
A set gives up a name when its first `runnerLabel` changes or when the `RunnerSet` is deleted.

[Investigation J](q1344-scaleset-delete.md) is why the order matters: GitHub deletes a scale set that still has a queued job, the job stays queued, and the next scale set of that name receives it.

## The five answers

| Question | Answer |
|---|---|
| Where is the name recorded? | In `RunnerSet.status`, by the AGC, before the scale set is registered, so a rename never opens a gap. On a delete, the finalizer keeps the object and its record. [Other places were ruled out](#where-the-record-of-a-name-lives). |
| What says the queue is empty? | Two zero readings of GitHub's assigned and running counts, with one unanswered poll between them that offered a free slot, and no re-run of the old name's jobs waiting in the AGC. |
| What ends a drain that cannot finish? | A deadline, 24 hours by default. The AGC then deletes the scale set, frees the name and reports the jobs left behind. A set can ask for those jobs to be cancelled first. |
| What if GitHub never answers the delete? | The AGC retries for 10 minutes past the deadline and then releases. Deleting a gateway clears its sets first. If no AGC can run, or the namespace was deleted first, [a person clears the set](#two-cases-stay-manual). |
| What about a rename back, an upgrade or a rollback? | A name its own gateway wants again stops retiring and keeps its scale set. A rollback falls back to today's behaviour. |

## What changed in the build

The readings of 2026-12-28 ([what the counts arm found](#what-the-counts-arm-found)) and the code moved these parts of the design:

- **The two readings fetch the scale set by `id`.** A session refresh carries no job counts at all, so it cannot take them.
  A count missing from the answer is not a zero.
- **The queued count is not evidence.** `totalAvailableJobs` read 0 with a job queued on every call measured.
  The unanswered poll is what shows that nothing is queued, and the assigned count catches a job the listener lost track of.
- **The first reading waits for the AGC's own jobs too.** It is taken only while no re-run is waiting, so that a re-run made just before it is a queued job the following poll finds.
- **A full set can take one queued job it cannot run yet.** After a zero reading the draining listener offers at least one slot whatever the set's capacity, because no other call shows a queued job.
  A job it is given waits for a free worker like any other, and the drain starts its test again.
- **The ledger entries of a released name are not dropped at the deadline.** Each is refused when its re-run comes due, with an Event naming the run, because the AGC then reads that the set no longer holds the name (`reason="scale_set_released"`).
  An entry that does not say which runner had the job holds every drain of its set until it ends or the deadline passes.
- **`already_gone` is an outcome of its own**, for a scale set somebody else had deleted.
- **A change of `scaleSetDrainTimeout` moves a running deadline only if the value differs from the one the deadline came from**, so a deadline brought forward by hand stays.
  A longer value never moves it earlier, a shorter one never later.
- **A set deleted together with its gateway gets one delete attempt per scale set, and none after the first failure**, because the GMC waits 90 seconds for all of the gateway's sets.

`Cancel` differs from its design in six ways:

- **It offers ten slots more than GitHub counts jobs**, not one at a time, because an assigned job uses a slot and would otherwise hide the queued ones behind it.
- **It covers jobs already assigned and not started**, those with an idle worker included, not only queued ones.
- **A job a runner has started is left alone, and does not hold the delete.** It is still cancelled if its run has another job that is waiting, because GitHub cancels a run and not a job.
- **It cancels nothing until a poll has delivered nothing.** A new session, after a rename with `"0s"` or an AGC restart, reports each running job as assigned again before it reports it as started.
  So the AGC first reads all of that while asking for no job, which adds one long poll of about 50 seconds.
  A start in the saved state protects its job too.
  A job that starts while its cancel is on its way is still cancelled.
- **It has eight minutes past the deadline**, which leaves two of the release's ten for the delete.
- **It ends as `cancelled` only when a poll that offered free slots delivered nothing and no re-run is waiting.** A failed cancel, or an assigned job the AGC has no record of, makes it `deadline`, and the Event says how many were cancelled and how many were not.
  The number still queued is not known, so it is not reported.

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

`RunnerSet.status` gains one optional list, keyed by `name` and `githubURL` together, that only the AGC writes:

```yaml
status:
  scaleSets:
    - name: ci-large                       # the live name
      githubURL: https://github.com/acme
      gatewayUID: 5b1f…                    # the gateway object it was served under
      runnerSetUID: 91c0…                  # this RunnerSet object
      id: 31
    - name: ci                             # given up, still draining
      githubURL: https://github.com/acme
      gatewayUID: 5b1f…
      runnerSetUID: 91c0…
      id: 29
      retiringSince: "2026-12-27T20:26:00Z"
      drainTimeout: 24h                    # the timeout that deadline came from
      deadline: "2026-12-28T20:26:00Z"
```

The AGC writes the name, URL and both UIDs **before** it registers a scale set, and `id` as soon as GitHub has returned it, before opening a session.
The old name is therefore already recorded when an operator edits the label, and stays reserved whether or not an AGC or GMC is running at that moment.
Recording it in reaction to the rename would leave a gap between the stored edit and the AGC's next write.
That write has to succeed before the AGC goes on, unlike its other status writes, which let a conflict pass and wait for the next reconcile.
A retry after a conflict works the list out again from a fresh read, so it cannot undo someone else's edit.

An entry is retiring when its name is not the set's first label, or its GitHub scope is not that of the set's gateway.
The second half covers a set that keeps its label and moves to a gateway on another organization.
Scopes are compared the way admission compares them (`GitHubScope`), so a different spelling of one URL retires nothing.
That is derived from the spec on every reconcile, so a restart needs no other state.
`retiringSince` starts the clock, and [`deadline` and `drainTimeout`](#the-deadline-is-recorded-not-worked-out) are written with it.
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
  Velero restores status only when asked to, and the [admission policy](#who-may-change-the-record) then refuses a status that carries entries; the AGC writes the set's status afresh.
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
`drainTimeout` keeps the timeout it came from.
The AGC moves the deadline only when the timeout in effect differs from that one, after an edit or a new default, so a deadline [brought forward by hand](#fixing-a-record-by-hand) stays where it was put:

- **A longer timeout** moves it later, to `retiringSince` plus the new timeout.
  This stops ten minutes past the recorded deadline, when the AGC gives up, which leaves five minutes before the record lapses.
- **A shorter one** moves it earlier, but never to before the moment of writing.
  `"0s"` an hour into a drain therefore means "now", and the AGC still has its ten minutes to cancel and delete.
  A deadline already reached is not moved again.

Working it out from the timeout each time would fail both ways.
A shorter timeout would put the deadline in the past and free the name with its jobs still queued, and a longer one would revive a record that had lapsed.

### What admission does with an entry

Admission already lists every `RunnerSet`.
It will also count each held entry as a taken name, scoped by the entry's own `githubURL`, so a retiring name stays reserved after the gateway is deleted.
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
[GAG's API rule](../development/api-review.md#status-reports-it-does-not-control) says never to rest a spec decision on a value only status carries.
Most of this design does not touch it:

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
  For up to one long poll either listener can act on an old count, so the two can be assigned more jobs than the ceiling; [the worker ceiling still holds](../design/04-operational-flows.md#the-ladder-as-an-integer-scale-set-tier-q443).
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

**The listener must also survive losing its scale set.** On a 404 it opens a new session, first on the `id` it already has (`reopenSession`).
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
| `Cancel` | Force-cancels the runs of the jobs that have not started, then does the same | Nothing, unless a cancel fails or time runs out |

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
It also removes the set's ConfigMaps, so a re-run waiting in the failure ledger is lost.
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
- **If it had not**, the name stays reserved until an AGC returns, the gateway is deleted, or someone [removes the entry](#fixing-a-record-by-hand).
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
| New controllers on the old CRDs | The API server drops the unknown field. The AGC sees its write come back without the entry and handles a rename and a delete as today: the set is released at once, and the old scale set stays. |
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
- **A name given up twice within minutes.** A job assigned when its scale set was deleted came back to a re-created scale set after 300 seconds, in one reading.
  Five minutes is what that job took, not a limit GitHub documents.
  A name deleted under an assigned job, taken again and given up again inside that time can read empty while the job is on its way.
- **GitHub Enterprise Server** is unmeasured.
- **A job queued after the delete** goes to whoever takes the label next, as any job does.
- **Moving an unpinned adoption into the default runner group** stays ruled out, for the reason in [05-security.md](../design/05-security.md#cross-tenant-job-acquisition-via-a-shared-scale-set-name).

## Measurements to take before the delete ships

**Taken on 2026-12-27 on github.com; reading 1 came back unreadable.** The probe is a third arm of Investigation J, `drained` ([`ssdelete_drained.go`](../../cmd/probe/ssdelete_drained.go)), against the same fixture workflow.
It is [credential-gated](../development/testing.md#the-credential-gated-probe-scenarios), and each run needs the maintainer's go-ahead.

### What GitHub answered

| # | Question | Answer |
|---|---|---|
| 1 | Does a session refresh count a job queued while no slot is offered? | **Unreadable, in both runs.** The refresh answered 200 with no statistics at all, 8 times of 8, while the job was queued |
| 2 | Is a second session refused while the first is open? | **Yes**, with a 409, in both runs |
| 3 | Is a delete accepted with the caller's session open? | **Yes**, 204, and the lookup by name then found nothing |
| 4 | Does a second delete of the same `id` return 404? | **No.** It is accepted too, 204 |
| 5 | What happens to a running job when its scale set is deleted? | **It survives.** It ran on for three and a half minutes and concluded `success`. Its `JobCompleted` still reached the old session |
| 6 | What do the poll, the refresh and a new session of a deleted scale set answer? | **The poll never fails**: in five minutes it delivered three messages and answered 202 twice. **The refresh answers 400**, `RunnerScaleSetSessionExpiredException`. **A new session answers 404** |

Readings 3 to 6 were taken once.
Whether the poll is refused once the queue token expires is still unmeasured.

**Three of these change what is written elsewhere on this page:**

- **The empty-queue signal cannot be read as designed.** [Conditions 1 and 3](#two-zero-readings-and-an-unanswered-poll-say-the-queue-is-empty) take their counts from a session refresh, which carries none.
- **The listener has to look for a missing scale set.** The poll never says so, so it refreshes an idle session on a timer and reads the 400 as a session that is gone ([#2745](https://github.com/actions-gateway/github-actions-gateway/pull/2745)).
- **A repeated delete says nothing about whether the scale set was there.** The lookup by name stays the test.

Run 1 is [workflow run 52239592517](https://github.com/actions-gateway/github-actions-gateway/actions/runs/52239592517) on scale set 38, and run 2 is [52241082637](https://github.com/actions-gateway/github-actions-gateway/actions/runs/52241082637) on scale set 39, both from the branch of [#2746](https://github.com/actions-gateway/github-actions-gateway/pull/2746).
Run 1 stopped before its delete: its wait for an empty queue reads the refresh's counts, so it timed out.
Run 2's runner was the `ghcr.io/actions/actions-runner:2.339.1` image.
Both left nothing registered.

<details>
<summary>The log lines, shortened (times are UTC-8)</summary>

Run 1:

```text
22:28:09 "wire" op=ServiceCall method=POST path=runnerscalesets/38/sessions status=200 elapsed=157ms bodyLen=2293
22:28:09 "wire" op=ServiceCall method=PATCH path=runnerscalesets/38/sessions/99345198-4d1b-408c-b75c-29a691ce32e3 status=200 elapsed=135ms bodyLen=2104
22:33:10 "READING 1 UNREADABLE" reason="no statistics came back, or the job was no longer queued" jobStatus=queued refreshes=4 withStatistics=0
22:33:10 "wire" op=ServiceCall method=PATCH path=runnerscalesets/38/sessions/99345198-4d1b-408c-b75c-29a691ce32e3 status=200 elapsed=213ms bodyLen=2104
22:33:10 "wire" op=ServiceCall method=POST path=runnerscalesets/38/sessions status=409 elapsed=147ms bodyLen=316
22:33:10 "wire" op=ServiceCall method=PATCH path=runnerscalesets/38/sessions/99345198-4d1b-408c-b75c-29a691ce32e3 status=200 elapsed=143ms bodyLen=2104
22:33:10 "READING 2 SECOND-SESSION-REFUSED" answer="scaleset: session already exists (HTTP 409)" firstSessionRefresh=accepted
22:38:11 "probe failed" error="the queue was not empty within 5m0s of cancelling the run"
```

Run 2, from the end of reading 1:

```text
22:43:48 "READING 1 UNREADABLE" reason="no statistics came back, or the job was no longer queued" jobStatus=queued refreshes=4 withStatistics=0
22:43:48 "wire" op=ServiceCall method=PATCH path=runnerscalesets/39/sessions/8df24043-9af7-4a86-ac07-be6ef7588b14 status=200 elapsed=143ms bodyLen=2104
22:43:48 "wire" op=ServiceCall method=POST path=runnerscalesets/39/sessions status=409 elapsed=112ms bodyLen=316
22:43:48 "wire" op=ServiceCall method=PATCH path=runnerscalesets/39/sessions/8df24043-9af7-4a86-ac07-be6ef7588b14 status=200 elapsed=117ms bodyLen=2104
22:43:48 "READING 2 SECOND-SESSION-REFUSED" answer="scaleset: session already exists (HTTP 409)" firstSessionRefresh=accepted
22:43:49 "wire" op=GetMessage method=GET path=scalesets/message status=200 elapsed=418ms bodyLen=906
22:43:49 "message" messageId=100000001 body="[{\"messageType\":\"JobAssigned\",\"repositoryName\":\"github-actions-gateway\",\"ownerName\":\"actions-gateway\",\"jobWorkflowRef\":\"actions-gateway/github-actions-gateway/.github/workflows/q1344-ssdelete-probe.yml@refs/heads/claude/q1344-probe-drained\",\"requestLabels\":[\"gag-q1344-ssdelete\"],\"scaleSetAssignTime\":\"2026-12-28T06:43:48.950084334Z\",\"jobId\":\"bff87403-e564-5883-9a2e-21cf31d37fad\",\"runnerAssignTime\":\"0001-01-01T00:00:00Z\",\"finishTime\":\"0001-01-01T00:00:00Z\",\"jobDisplayName\":\"ssdelete-job\",\"workflowRunId\":52241...(truncated)"
22:44:20 "wire" op=ServiceCall method=PATCH path=runnerscalesets/39/sessions/8df24043-9af7-4a86-ac07-be6ef7588b14 status=200 elapsed=143ms bodyLen=2104
22:44:21 "wire" op=ServiceCall method=DELETE path=runnerscalesets/39 status=204 elapsed=142ms bodyLen=0
22:44:21 "wire" op=ServiceCall method=GET path=runnerscalesets status=200 elapsed=114ms bodyLen=22
22:44:21 "READING 3 DELETE-ACCEPTED" scaleSetId=39 answer=accepted
22:44:21 "wire" op=ServiceCall method=DELETE path=runnerscalesets/39 status=204 elapsed=126ms bodyLen=0
22:44:21 "READING 4 SECOND-DELETE-ACCEPTED" scaleSetId=39 answer=accepted
22:44:21 "wire" op=GetMessage method=GET path=scalesets/message status=200 elapsed=167ms bodyLen=906
22:44:21 "message" messageId=100000001 body="[{\"messageType\":\"JobAssigned\",\"repositoryName\":\"github-actions-gateway\",\"ownerName\":\"actions-gateway\",\"jobWorkflowRef\":\"actions-gateway/github-actions-gateway/.github/workflows/q1344-ssdelete-probe.yml@refs/heads/claude/q1344-probe-drained\",\"requestLabels\":[\"gag-q1344-ssdelete\"],\"scaleSetAssignTime\":\"2026-12-28T06:43:48.950084334Z\",\"jobId\":\"bff87403-e564-5883-9a2e-21cf31d37fad\",\"runnerAssignTime\":\"0001-01-01T00:00:00Z\",\"finishTime\":\"0001-01-01T00:00:00Z\",\"jobDisplayName\":\"ssdelete-job\",\"workflowRunId\":52241...(truncated)"
22:44:51 "wire" op=GetMessage method=GET path=scalesets/message status=200 elapsed=153ms bodyLen=981
22:44:51 "message" messageId=100000002 body="[{\"messageType\":\"JobStarted\",\"repositoryName\":\"github-actions-gateway\",\"ownerName\":\"actions-gateway\",\"jobWorkflowRef\":\"actions-gateway/github-actions-gateway/.github/workflows/q1344-ssdelete-probe.yml@refs/heads/claude/q1344-probe-drained\",\"requestLabels\":[\"gag-q1344-ssdelete\"],\"scaleSetAssignTime\":\"2026-12-28T06:43:48.950084334Z\",\"jobId\":\"bff87403-e564-5883-9a2e-21cf31d37fad\",\"runnerAssignTime\":\"2026-12-28T06:43:52.967803563Z\",\"finishTime\":\"0001-01-01T00:00:00Z\",\"jobDisplayName\":\"ssdelete-job\",\"workflowRun...(truncated)"
22:46:11 "wire" op=GetMessage method=GET path=scalesets/message status=202 elapsed=50.151s bodyLen=0
22:47:31 "wire" op=GetMessage method=GET path=scalesets/message status=202 elapsed=50.145s bodyLen=0
22:48:02 "wire" op=GetMessage method=GET path=scalesets/message status=200 elapsed=153ms bodyLen=1018
22:48:02 "message" messageId=100000003 body="[{\"messageType\":\"JobCompleted\",\"repositoryName\":\"github-actions-gateway\",\"ownerName\":\"actions-gateway\",\"jobWorkflowRef\":\"actions-gateway/github-actions-gateway/.github/workflows/q1344-ssdelete-probe.yml@refs/heads/claude/q1344-probe-drained\",\"requestLabels\":[\"gag-q1344-ssdelete\"],\"scaleSetAssignTime\":\"2026-12-28T06:43:48.950084334Z\",\"jobId\":\"bff87403-e564-5883-9a2e-21cf31d37fad\",\"runnerAssignTime\":\"2026-12-28T06:43:52.967803563Z\",\"finishTime\":\"2026-12-28T06:47:58.700506883Z\",\"jobDisplayName\":\"ssdelete-job\",...(truncated)"
22:49:22 "wire" op=ServiceCall method=PATCH path=runnerscalesets/39/sessions/8df24043-9af7-4a86-ac07-be6ef7588b14 status=400 elapsed=464ms bodyLen=310
22:49:22 "wire" op=ServiceCall method=POST path=runnerscalesets/39/sessions status=404 elapsed=112ms bodyLen=270
22:49:22 "READING 6 DELETED-SCALE-SET-ANSWERS" poll="not refused before the timeout" noMessagePolls=2 messages=3 polledFor=5m0.000729375s refresh="scaleset: PATCH /_apis/runtime/runnerscalesets/39/sessions/8df24043-9af7-4a86-ac07-be6ef7588b14: unexpected status 400: {\"$id\":\"1\",\"errorCode\":0,\"eventId\":3000,\"innerException\":null,\"message\":\"The session identifier 8df24043-9af7-4a86-ac07-be6ef7588b14 is not valid.\",\"typeKey\":\"RunnerScaleSetSessionExpiredException\",\"typeName\":\"GitHub.Actions.Runtime.WebApi.RunnerScaleSetSessionExpiredException, GitHub.Actions.Runtime.WebApi\"}" createSession="scaleset: POST /_apis/runtime/runnerscalesets/39/sessions: scaleset: not found (HTTP 404)"
22:49:23 "READING 5 RUNNING-JOB-SURVIVED" jobId=161550481608 status=completed conclusion=success
22:49:23 "wire" op=ServiceCall method=DELETE path=runnerscalesets/39/sessions/8df24043-9af7-4a86-ac07-be6ef7588b14 status=400 elapsed=147ms bodyLen=310
```

</details>

### What each reading was for

| # | Reading | If the answer was no |
|---|---|---|
| 1 | With a job queued and capacity zero, does a session refresh report `totalAvailableJobs` above zero? | The poll alone decides, and a set with no room may take one job it cannot run |
| 2 | Does GitHub refuse a second session while the first is open? The repository asserts it from upstream behaviour and has [not measured it](../design/05-security.md#cross-tenant-job-acquisition-via-a-shared-scale-set-name) | Holding the session no longer proves nobody else is serving. The zero counts and the re-creating listener are what remain |
| 3 | Does GitHub accept a delete while the caller's session is open? Investigation J deleted with none | The AGC closes the session and deletes at once, leaving a moment in which another client could adopt |
| 4 | Does a second delete of the same `id` return 404? | Nothing changes: the lookup by name decides |
| 5 | What happens to a running job when its scale set is deleted at the deadline? | If GitHub ends the job, the deadline has to say so |
| 6 | What do the poll, the token refresh and a new session of a deleted scale set answer? | The listener re-creates a missing scale set only once a poll or a refresh fails. If every poll answers that there is no message, it notices nothing until the queue token expires and a poll is refused. It then refreshes the token, and a 404 there leads it to a new session. So the refresh's answer decides whether it waits one token lifetime or for ever |

### Running it

Each run needs its own fixture job.
Dispatch the fixture before each run.

```bash
gh workflow run q1344-ssdelete-probe.yml --repo actions-gateway/github-actions-gateway
```

**Without a runner**, the arm empties the queue and then deletes.
Against github.com it stops at the wait for an empty queue, so it gives readings 1 and 2 only.
It passes the key as a file path, per [github-app-credentials.md](../development/github-app-credentials.md):

```bash
GITHUB_APP_ID=3752347 GITHUB_APP_INSTALLATION_ID=135739122 GITHUB_APP_PRIVATE_KEY="$KEY_FILE" GITHUB_ORG_URL=https://github.com/actions-gateway/github-actions-gateway PROBE_SSDELETE_TEST=true PROBE_SSDELETE_ARM=drained go run -C cmd/probe .
```

**With a runner**, it deletes under a running job and gives all six.
Add `PROBE_SSDELETE_JITCONFIG_FILE=<absolute path of a file that does not exist>`.
When the log says `START A RUNNER NOW`, start one within five minutes, from an unpacked [actions/runner](https://github.com/actions/runner/releases) in another terminal:

```bash
./run.sh --jitconfig "$(cat <that path>)"
```

The file is a runner credential; the probe creates it readable by its owner alone and removes it at the end.

Each result is a `READING <n>` log line, with every call's HTTP status in the `wire` lines beside it.

### Two more arms, for the counts and the unstarted job

Reading 1 left the empty-queue signal without a source for its counts, and reading 5 covered a running job only.
Two more arms take what is missing ([`ssdelete_counts.go`](../../cmd/probe/ssdelete_counts.go)).
**Both ran on 2026-12-28.** [The counts arm](#what-the-counts-arm-found) settles where the counts come from, and [the unstarted arm](#what-the-unstarted-arm-found) that an assigned job goes back to the queue.

- **`PROBE_SSDELETE_ARM=counts`** reads the counts from four calls: a session create, a session refresh, and a fetch of the scale set by `id` and by name.
  It does so with no job queued (reading 7), one queued (8), one assigned and not started (9), and once that job is cancelled (10).
  Dispatch the fixture when the log says `QUEUE THE FIXTURE JOB NOW`, not before.
  `PROBE_SSDELETE_WINDOW` is the time spent on each reading.
- **`PROBE_SSDELETE_ARM=unstarted`** deletes the scale set with its session open and the job assigned.
  It then re-creates a scale set under the same name and reports, as `VERDICT 4`, whether that one receives the job within `PROBE_SSDELETE_TIMEOUT`.
  Dispatch the fixture before the run.

Each counts reading names its source.
`COUNTS-RIGHT` means the last answer matched the state, `COUNTS-WRONG` that it did not, and `COUNTS-MISSING` that no answer carried counts.
A single absent field shows as `missing` and never counts as a zero.
`firstRight` and `lastWrong` say how long the count took to follow the job, to the nearest `PROBE_SSDELETE_INTERVAL`.

### What the counts arm found

A session create, a fetch by `id` and a lookup by name gave the same counts in every sample that was answered:

| # | State of the job | `totalAvailableJobs` | `totalAssignedJobs` |
|---|---|---|---|
| 7 | None queued | 0 | 0 |
| 8 | One queued for two minutes, assigned to nobody | **0**, 22 samples of 22 | 0 |
| 9 | Assigned, not started | 0 | 1, from the first sample, under half a second after the assignment |
| 10 | Finished by a cancel | 0 | 0, from the first sample, under half a second after the cancel |

- **A fetch by `id` carries the counts**, on one call and with no change to the session.
- **`totalAvailableJobs` does not count a job that is only queued.** A zero there says nothing about the queue.
  Only a poll that offers a free slot shows such a job.
- **`totalAssignedJobs` follows an assigned job at once**, and an idle scale set answers an explicit zero, not a missing field.
- **A session refresh carried no counts** in any state, 74 samples of 74.

Not covered: a running job.
[Investigation E2](archive/q264-scale-set-protocol-phases.md) saw one counted as assigned in the statistics on a queue message, which these calls may or may not match.

The run is [workflow run 52416288897](https://github.com/actions-gateway/github-actions-gateway/actions/runs/52416288897) on scale set 40, from the branch of [#2766](https://github.com/actions-gateway/github-actions-gateway/pull/2766).
In reading 10, three of the eleven rounds lost some or all of their calls when the network connection of the machine running the probe dropped for about 75 seconds; the samples on either side agree.
It left nothing registered.

<details>
<summary>The readings as logged (times are UTC-8)</summary>

```text
16:20:28 "counts" reading=7 source=create-session after=163ms counts="available=0 assigned=0 running=0"
16:20:28 "counts" reading=7 source=get-by-id after=294ms counts="available=0 assigned=0 running=0"
16:20:29 "counts" reading=7 source=get-by-name after=435ms counts="available=0 assigned=0 running=0"
16:20:29 "counts" reading=7 source=refresh-session after=544ms counts=none
16:22:28 "READING 7 COUNTS-RIGHT" state="no job queued yet" source=create-session last="available=0 assigned=0 running=0" samples=22 right=22 missing=0 failed=0 firstRight=163ms lastWrong=0s
16:22:28 "READING 7 COUNTS-RIGHT" state="no job queued yet" source=get-by-id last="available=0 assigned=0 running=0" samples=22 right=22 missing=0 failed=0 firstRight=294ms lastWrong=0s
16:22:28 "READING 7 COUNTS-RIGHT" state="no job queued yet" source=get-by-name last="available=0 assigned=0 running=0" samples=22 right=22 missing=0 failed=0 firstRight=435ms lastWrong=0s
16:22:28 "READING 7 COUNTS-MISSING" state="no job queued yet" source=refresh-session last=none samples=22 right=0 missing=22 failed=0 firstRight=0s lastWrong=1m59.237s
16:22:36 "counts" reading=8 source=create-session after=156ms counts="available=0 assigned=0 running=0"
16:22:37 "counts" reading=8 source=get-by-id after=631ms counts="available=0 assigned=0 running=0"
16:22:37 "counts" reading=8 source=get-by-name after=737ms counts="available=0 assigned=0 running=0"
16:22:37 "counts" reading=8 source=refresh-session after=850ms counts=none
16:24:36 "READING 8 COUNTS-WRONG" state="one job queued" source=create-session last="available=0 assigned=0 running=0" samples=22 right=0 missing=0 failed=0 firstRight=0s lastWrong=1m58.425s
16:24:36 "READING 8 COUNTS-WRONG" state="one job queued" source=get-by-id last="available=0 assigned=0 running=0" samples=22 right=0 missing=0 failed=0 firstRight=0s lastWrong=1m58.561s
16:24:36 "READING 8 COUNTS-WRONG" state="one job queued" source=get-by-name last="available=0 assigned=0 running=0" samples=22 right=0 missing=0 failed=0 firstRight=0s lastWrong=1m58.662s
16:24:36 "READING 8 COUNTS-MISSING" state="one job queued" source=refresh-session last=none samples=22 right=0 missing=22 failed=0 firstRight=0s lastWrong=1m58.774s
16:24:38 "counts" reading=9 source=create-session after=151ms counts="available=0 assigned=1 running=0"
16:24:38 "counts" reading=9 source=get-by-id after=265ms counts="available=0 assigned=1 running=0"
16:24:38 "counts" reading=9 source=get-by-name after=383ms counts="available=0 assigned=1 running=0"
16:24:38 "counts" reading=9 source=refresh-session after=511ms counts=none
16:26:37 "READING 9 COUNTS-RIGHT" state="the job assigned, not started" source=create-session last="available=0 assigned=1 running=0" samples=22 right=22 missing=0 failed=0 firstRight=151ms lastWrong=0s
16:26:37 "READING 9 COUNTS-RIGHT" state="the job assigned, not started" source=get-by-id last="available=0 assigned=1 running=0" samples=22 right=22 missing=0 failed=0 firstRight=265ms lastWrong=0s
16:26:37 "READING 9 COUNTS-RIGHT" state="the job assigned, not started" source=get-by-name last="available=0 assigned=1 running=0" samples=22 right=22 missing=0 failed=0 firstRight=383ms lastWrong=0s
16:26:37 "READING 9 COUNTS-MISSING" state="the job assigned, not started" source=refresh-session last=none samples=22 right=0 missing=22 failed=0 firstRight=0s lastWrong=1m58.717s
16:26:39 "counts" reading=10 source=create-session after=141ms counts="available=0 assigned=0 running=0"
16:26:39 "counts" reading=10 source=get-by-id after=268ms counts="available=0 assigned=0 running=0"
16:26:39 "counts" reading=10 source=get-by-name after=432ms counts="available=0 assigned=0 running=0"
16:26:39 "counts" reading=10 source=refresh-session after=539ms counts=none
16:28:38 "READING 10 COUNTS-RIGHT" state="the job finished" source=create-session last="available=0 assigned=0 running=0" samples=8 right=8 missing=0 failed=3 firstRight=141ms lastWrong=0s
16:28:38 "READING 10 COUNTS-RIGHT" state="the job finished" source=get-by-id last="available=0 assigned=0 running=0" samples=9 right=9 missing=0 failed=2 firstRight=268ms lastWrong=0s
16:28:38 "READING 10 COUNTS-RIGHT" state="the job finished" source=get-by-name last="available=0 assigned=0 running=0" samples=9 right=9 missing=0 failed=2 firstRight=432ms lastWrong=0s
16:28:38 "READING 10 COUNTS-MISSING" state="the job finished" source=refresh-session last=none samples=8 right=0 missing=8 failed=3 firstRight=0s lastWrong=1m57.063s
```

</details>

### What the unstarted arm found

**The job goes back to the queue, and the next scale set of that name receives it.** It took five minutes, for one job measured once.

- GitHub accepted the delete with the session open and the job assigned, and the job still read `queued`.
- A scale set of the same name was created one second later.
  Five polls of it in a row, each offering a slot, came back empty over four minutes.
- The sixth delivered the job, 300 seconds after its first assignment, with a new `jobId`.

So a delete under an assigned job does not lose the job, and it hides it.
Here the name looked empty to a poll for five minutes, and then the job arrived.
The drain has to see nothing assigned before it deletes, and unanswered polls alone would have been wrong here.

**Five minutes is not a limit.** On a live scale set GitHub [withdrew an untaken assignment twice](q645-abandoned-completion.md#github-cancelled-nothing-in-41-minutes), after 5:01 and 5:00, and then let the third stand for 31 minutes.
This run deleted under a first assignment.
How long a later one hides its job is unmeasured.

The run is [workflow run 52417198830](https://github.com/actions-gateway/github-actions-gateway/actions/runs/52417198830) on scale sets 41 and 42, from the branch of [#2766](https://github.com/actions-gateway/github-actions-gateway/pull/2766).
It left nothing registered.

<details>
<summary>The log lines, shortened (times are UTC-8)</summary>

```text
16:29:09 "scale set created" id=41 name=gag-q1344-ssdelete runnerGroupId=1
16:29:12 "wire" op=GetMessage method=GET path=/scalesets/message status=200 elapsed=688ms bodyLen=905
16:29:12 "observed message" messageId=100000001 scaleSetAssignTime=2026-12-29T00:29:12.911893412Z jobId=59325254-0588-5bbf-a74a-56f88abba634
16:29:12 "fixture job assigned" runId=52417198830 jobId=162143734509
16:29:13 "READING 3 DELETE-ACCEPTED" scaleSetId=41 answer=accepted
16:29:13 "the job after the delete" jobId=162143734509 status=queued conclusion=""
16:29:14 "scale set created" id=42 name=gag-q1344-ssdelete runnerGroupId=1
16:30:04 "wire" op=GetMessage method=GET path=/scalesets/message status=202 elapsed=50.218s bodyLen=0
16:30:54 "wire" op=GetMessage method=GET path=/scalesets/message status=202 elapsed=50.221s bodyLen=0
16:31:45 "wire" op=GetMessage method=GET path=/scalesets/message status=202 elapsed=50.236s bodyLen=0
16:32:35 "wire" op=GetMessage method=GET path=/scalesets/message status=202 elapsed=50.329s bodyLen=0
16:33:25 "wire" op=GetMessage method=GET path=/scalesets/message status=202 elapsed=50.203s bodyLen=0
16:34:13 "wire" op=GetMessage method=GET path=/scalesets/message status=200 elapsed=47.529s bodyLen=905
16:34:13 "observed message" messageId=100000001 scaleSetAssignTime=2026-12-29T00:34:13.181810659Z jobId=01cb5ec8-d1c4-5b0a-8a38-d1ae61ba9555
16:34:13 "VERDICT 4 JOB-INHERITED" scaleSetId=42 runId=52417198830 jobId=01cb5ec8-d1c4-5b0a-8a38-d1ae61ba9555
16:34:15 "scale set deleted" scaleSetId=42
```

</details>

### What makes a reading invalid

- **Reading 1** reports `UNREADABLE` when no statistics came back, or the job was no longer queued when the count was read.
  `QUEUED-JOB-NOT-COUNTED` with `assigned` above zero means GitHub counts the job there instead, and the drain counts that too.
- **Reading 2** counts only if `firstSessionRefresh` says `accepted`.
  Otherwise the first session was not open, and a refusal has another cause.
- **Reading 4** says nothing if reading 3 did not delete the scale set.
  The run stops there.
- **Reading 5** needs the job `in_progress` at the delete, and the run fails if it was not.
  `RUNNING-JOB-SURVIVED` means the job concluded `success`; any other conclusion reads `RUNNING-JOB-ENDED`, a runner stopped by hand included.
- **Reading 6** is taken only when the scale set was deleted with the session open.
  It polls until a poll fails, for at most `PROBE_SSDELETE_TIMEOUT` (5 min).
  `noMessagePolls` counts the 202s before that, and `messages` the messages still delivered.
  `not refused before the timeout` does not show that a later poll would answer the same.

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

**Decided 2026-12-27: `RunnerSet.status`, written by the AGC alone.** The component that applies a spec records in that object's status what it last applied.
Here that is the AGC, because a scale set's name comes from a `RunnerSet`, and the AGC is what reconciles one.
It adds no permission and no object for each set, and an operator sees the drain on the set itself.
Its one weakness is an older AGC, which erases a field it does not know, so a rollback mid-drain [falls back to today's behaviour](#an-upgrade-rollback-or-restore-mid-drain-falls-back-to-todays-behaviour).

#### Who may change the record

**Decided 2026-12-27: anyone who can write a set's status can remove an entry or end its drain, and nobody can use that access to reach another tenant's runners or jobs.** Operators do edit status by hand to get past a bug, so doing it has to be safe.
Left alone it is not: an entry's `id` and `githubURL` pick a scale set, and its `deadline` keeps a name from everyone else.

The chart gains a `ValidatingAdmissionPolicy` on `runnersets/status`, beside the five it ships.
The webhook does not see status writes, and a policy keeps working while the GMC is down.
It has two rules, and leaves the rest of the status alone:

1. **An entry can be added only under the set's current first label.** The cross-tenant name check applies to every name in a spec, so no entry can name a scale set this one never asked for.
2. **Only the set's own AGC can add or change an entry.** Anyone else can remove one, or bring its `deadline` forward.
   The AGC is known by its ServiceAccount, `<gateway>-agc` in the set's namespace.

The first rule is not enough by itself.
In the test below it let a status writer do two things:

- **Record the set's current name under another organization's URL**, which would hold the name there.
- **End a deadline and later move it out again.** Another tenant can take the name in between, and the AGC would then drain that tenant's scale set.
  A policy has no clock, so it cannot tell that the record had lapsed.

**Measured 2026-12-27 on local Kubernetes 1.35.5 and 1.37.0 clusters**, 1.35 being the oldest the charts accept.
They ran the real `RunnerSet` CRD with this list added, and `kubectl` acting as each identity; no GAG controller ran.
All 29 writes came out as expected on both: with no policy a status writer could record any name, and with these two rules the AGC's own writes passed, while anyone else could only remove an entry or bring its deadline forward.
Where the CRD does not have the list yet, the AGC's write passes and the field is dropped.

The rules as tested, for the build to start from:

```yaml
variables:
  - name: before
    expression: "has(oldObject.status) && has(oldObject.status.scaleSets) ? oldObject.status.scaleSets : []"
  - name: after
    expression: "has(object.status) && has(object.status.scaleSets) ? object.status.scaleSets : []"
  - name: isAGC
    expression: "request.userInfo.username == 'system:serviceaccount:' + request.namespace + ':' + object.spec.gatewayRef.name + '-agc'"
validations:
  - expression: >-
      variables.after.all(n, n.name == object.spec.runnerLabels[0] ||
      variables.before.exists(o, o.name == n.name && o.githubURL == n.githubURL))
    message: "a scale set can be recorded only under the set's current first runnerLabel"
    reason: Forbidden
  - expression: >-
      variables.isAGC || variables.after.all(n, variables.before.exists(o,
      o.name == n.name && o.githubURL == n.githubURL &&
      o.gatewayUID == n.gatewayUID && o.runnerSetUID == n.runnerSetUID &&
      has(o.id) == has(n.id) && (!has(o.id) || o.id == n.id) &&
      has(o.retiringSince) == has(n.retiringSince) && (!has(o.retiringSince) || o.retiringSince == n.retiringSince) &&
      has(o.drainTimeout) == has(n.drainTimeout) && (!has(o.drainTimeout) || o.drainTimeout == n.drainTimeout) &&
      has(o.deadline) == has(n.deadline) && (!has(o.deadline) || timestamp(n.deadline) <= timestamp(o.deadline))))
    message: "only the gateway's AGC may add or change a recorded scale set; anyone else may remove one or bring its deadline forward"
    reason: Forbidden
```

**The AGC's own writes always fit.** After a rename, one write adds the new label and marks the old entry, which is already there.
The same holds when the AGC was down for the rename.
If a set was renamed twice in that time, the middle name was never served and is not recorded.
After an older AGC has erased the list, the new one records the live name alone.
A spec edited between the AGC's read and its write fails the write as a conflict, before the policy matters.

**Write access to status is then worth about what write access to the same set's spec is.** Removing an entry frees a name early, as `scaleSetDrainTimeout: "0s"` does, and the set's own queued jobs are what is exposed.
Holding a name longer takes the spec.
Two things sit outside that:

- **Being able to run a pod as the AGC**, which [the built-in `edit` role](https://kubernetes.io/docs/reference/access-authn-authz/rbac/#user-facing-roles) has, gets past the second rule.
  Such a person already holds the AGC's GitHub credentials, so they gain no scale set.
  They can hold the set's current name in an organization those credentials do not reach.
  So can someone who creates that ServiceAccount for a gateway that does not exist, with no credentials at all.
  That is the exposure [Q1379](../queue/Q1379.md) already describes, by another route.
- **An install with `admissionPolicy.enabled: false`** has neither rule.
  There, write access to `runnersets/status` has to be granted as carefully as the App key.

[Q1379](../queue/Q1379.md) is about holding names in an organization the tenant cannot reach.
Its fix has to cover entries too, since the AGC writes one before it has registered anything at GitHub.

**A required prefix or suffix on the name was ruled out.** The scale-set name is the first label, which is what `runs-on` targets, so requiring one would break existing sets and the workflows that name them.

#### Fixing a record by hand

This is supported, with `kubectl edit runnerset <name> --subresource=status`.
It needs `get` and `patch` on `runnersets/status`, which is a separate permission from editing the set:

| Edit | What happens |
|---|---|
| Remove a retiring entry | The name is free at once. The AGC stops draining it, deletes nothing at GitHub, and does not write the entry back |
| Set its `deadline` to the current time | The AGC finishes as at any deadline. The name is free in 15 minutes even if no AGC is running |
| Set its `deadline` more than 15 minutes in the past | The same as removing it |
| Remove the live name's entry | Nothing is freed, because the name is still in the spec. The AGC writes the entry again, with the `id` its listener is using, since an entry without one is later released with no delete |
| Remove every entry of a `Terminating` set | The AGC takes the finalizer off and deletes nothing at GitHub. It never records a name again for a set being deleted |

Where nothing is deleted, the old scale set stays, so [retire it by hand](../operations/security-operations.md#retire-a-scale-set-when-its-runner-set-is-renamed-or-deleted) first.
While an AGC runs, `scaleSetDrainTimeout: "0s"` is the better way to end a drain.
With no AGC running, no status edit clears a stuck set: its finalizer [still has to be removed](#two-cases-stay-manual).

#### Places that were ruled out

- **`ActionsGateway.status`, written by the GMC.** The GMC does not apply the name, so it can miss a rename: a watch delivers the latest state, not every step.
  It cannot tell when a drain is over, because only the AGC talks to GitHub, and the AGC may only read gateways.
  The record would also go with the gateway, which frees names that are still draining.
- **A ConfigMap beside the set, copied to `status`.** It works, and survives an older AGC.
  It needs an admission policy too, since a role that may only edit ConfigMaps could otherwise point the AGC at another tenant's scale set, and that policy would refuse a Velero restore of it.
  The AGC would need `delete` on ConfigMaps, because [a foreground delete](#what-a-slower-delete-means-for-an-operator) removes one the set owns before the drain ends.
  Admission would read one more list across the cluster.
- **A ConfigMap in the GMC's namespace.** Each AGC would have to wait for the GMC and report back to it.
- **A CRD of its own.** It adds an API to support and a permission to write it, for a list the set can carry itself.
- **An annotation.** Anyone who can edit the set can remove it, and `kubectl replace` drops it.

Forbidding the rename instead was not open: a minor release may not tighten validation on a shipped field.

## The build

Each step can merge on its own, and nothing is deleted before the last.

1. The listener re-creates a scale set that has gone missing.
2. The probe arm, and its readings recorded here.
3. The status list, written by the AGC, the policy that guards it, the admission check that reads it, the condition that shows it, and the reworded API rule.
   The policy lands no later than the first write.
4. The gateway teardown that removes finalizers.
   Today the AGC adds a missing finalizer before it checks whether the gateway is terminating, so those two have to swap or it would put each one back.
   The GMC's wait has to skip a namespace that is being deleted, as its wait for pods does.
5. The draining listener, the empty-queue signal, the two spec fields, and the delete.
   `Cancel` followed separately.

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
- the policy refuses every field of an entry, a later-added one included, to anyone but the set's own AGC
- a status writer cannot end a deadline and then move it out again
- a deadline brought forward by hand is not moved back, and an entry removed by hand stays gone
- clearing the record of a `Terminating` set releases it
- a live entry removed by hand comes back with its `id`, and a later rename still deletes the scale set

### Docs that change with the build

- [api-review.md](../development/api-review.md#status-reports-it-does-not-control): the reworded rule.
- [tenant-onboarding.md](../operations/tenant-onboarding.md): write access to `runnersets/status` is worth about what write access to the set is, unless the admission policies are off.
- [05-security.md](../design/05-security.md#cross-tenant-job-acquisition-via-a-shared-scale-set-name): the open residual shrinks to [What stays open](#what-stays-open), and the reasoning on this page about records, sessions, the deadline and the policy moves there.
- [security-operations.md](../operations/security-operations.md#retire-a-scale-set-when-its-runner-set-is-renamed-or-deleted): the manual step stops being routine and covers only names given up before the upgrade and retirements that ended without a delete.
- [02-architecture.md](../design/02-architecture.md): the second listener and the split of `guards.json`.
- [troubleshooting.md](../operations/troubleshooting.md#tenant-namespace-stuck-terminating-on-agentpool-cleanup-finalizers) and [the v1 migration guide](../operations/migration-v1-to-v2.md#teardown-order-is-load-bearing-never-delete-the-namespace-first): a gateway delete clears its sets, the two manual cases and their order, a set that sits `Terminating` while it drains, a `Retiring` column that is out of date while the AGC is down, and [fixing a record by hand](#fixing-a-record-by-hand).
- [migration-from-arc.md](../operations/migration-from-arc.md#rollback): deleting a `RunnerSet` that took over ARC's scale set now deletes that scale set.
  Whether ARC re-creates it is unmeasured.
- The metrics, alerting and API references, and the `v2.3.0` upgrade notes.
