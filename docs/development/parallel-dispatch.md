# Parallel-dispatch playbook

How to clear a batch of backlog items by running several agent sessions in parallel: one session and pull request (PR) per task, coordinated by a single **dispatcher** session that carries each PR to verified-and-ready and hands it to the maintainer.
No worker merges, and the dispatcher enqueues only what the repo's standing merge grant leaves to it ([the merge model](#the-merge-model)).

**The process itself is two globally-installed skills** — [`session-orchestrator`](skills.md#session-orchestrator) for the dispatcher and [`session-worker`](skills.md#session-worker) for each worker — and this page does not restate them.
They own selection, spawning, the worker contract, the watcher loop, assignment and spacing, coordination, conflict principles, and the never-merge rule.
This page owns what is true of *this* repo: the gate, the throttle, the merge queue, the tooling under `scripts/agent/`, the hooks, and every measurement taken here.
Where the two disagree, this page wins, and both skills say so.
The role is called the **dispatcher** here; the skill calls it the orchestrator, and they are the same session.

The skills are private, so a contributor reading this page alone gets the deltas rather than the process, and what holds the rules for them is the tooling rather than the prose ([skills.md § What a contributor without the skills actually loses](skills.md#what-a-contributor-without-the-skills-actually-loses)).

Dispatch here is for roughly S–M Queue rows.
Larger or coupled work is not dispatched at all.

## How to start a run

Kick off a run with **`/goal`** — the goal's Stop hook is what keeps the dispatcher attending until the batch is done.
Point the condition at this playbook and fill in the run-specific knobs.
A ready-to-paste template:

> **`/goal`** Act as the **dispatcher** for a parallel-dispatch run, following `docs/development/parallel-dispatch.md`.
> Clear **[BATCH — e.g. "the remaining `1.0-gate` items in `docs/queue/`"]**: one worker session (task chip) and one PR per task, **max [N] concurrent** (from `scripts/agent/local-throttle.sh workers`).
> Spawn each worker by invoking `/session-worker` with only the delta; the skill carries the contract.
> Open every chip prompt with the literal first line `[dispatched-session]`.
> **You own assignment, merge ordering, and scope.** Verify each PR's scope and that its heavy gates ran, then **report it ready.
> I merge; you never do.** **No secret may be read, printed, logged, or passed to a model** — exclude any task needing real credentials and tell me.
> Minimize asks (only genuine decisions, e.g. a license choice).
> Document decisions in `tmp/`.
> I can stop or amend the rules anytime.

The knobs to set each run:

- **Batch / scope** — which items (a label filter, a Queue range, an explicit list).
  The release theme is no longer a knob to pre-state: the dispatcher asks for it before selecting anything, and "none" is a real answer ([what each half means here](#what-the-release-theme-means-here)).
- **Concurrency cap** — `scripts/agent/local-throttle.sh workers` sizes it for the machine you are on ([Concurrency and contention](#concurrency-and-contention)).
- **Exclusions** — anything needing real secrets or a live cluster; state it up front rather than making the dispatcher discover it mid-run.
- **Model per task** — the dispatcher sets each worker's model in its spawn prompt, and records the choice in the `tmp/` tracker alongside task → chip → PR → state.

Four practical notes:

- **The `[dispatched-session]` marker is a contract, and the wordings around it are not.** `claude-usage/compute_metrics.py` separates prompts a person wrote from openings the dispatcher composed, and before the marker it keyed on the `"You are "` prefix and on a brief naming the worker skill by path.
  Measured across 569 local sessions: 96 persona openings, a closed set running 2026-07-27 to 2026-08-04, 49 slash invocations, and 21 prose briefs carrying no marker at all.
  Two wordings sharing a prefix by luck is what that reading rests on, so a dispatcher who rephrases a brief silently re-files its sessions as human-authored.
  The literal marker is the one signal the dispatcher emits on purpose; keep it as the prompt's first line, where a `lstrip` finds it.

- You will **click each task chip** to start its session — that is the intended, secure mechanism.
  Do not ask for headless auto-start; the safety classifier blocks it.
- The condition above *references* this playbook, so the dispatcher must be able to read it from its checkout.
  If you are running a dispatch before this file has landed on the branch the dispatcher reads, paste the rules inline instead.
- A chip stays pending until someone starts or withdraws it, so record each one's `task_id` in the tracker's chip column and withdraw the chip once its session has run.
  Measured 2026-08-21: seven chips from a closed batch were started a second time, hours after all twelve of its PRs had merged, on briefs whose contention stamps were by then seven hours stale.

## The sub-agent rule is enforced here

Workers are task chips, never `Agent`/`Task` sub-agents.
`session-orchestrator` §1 owns the rule and the reasoning; what is local is that a `PreToolUse` hook (`scripts/agent/claude-no-subagent-workers-hook.sh`, wired in `.claude/settings.json`) fires when a spawn looks like a worker — it requests its own worktree, or its prompt carries PR-producing verbs (`gh pr create`, `git push`/`commit`, "open a PR", self-heal, `implement Q<NN>`) — and asks for confirmation, pointing back here.
It is a soft nudge (`ask`, not a block) tuned for low false positives: read-only agent types (`Explore`, `Plan`) pass untouched, so legitimate research and build agents are unaffected.
What the rule protects: a sub-agent shares the dispatcher's session, has no worktree or branch of its own, cannot open and self-heal its own PR, and dies when the dispatcher's turn ends.
The hook asks because it is stateless and cannot know whether a dispatch run is under way, so a false positive has to cost one keystroke and not a broken workflow.

## The worker contract (self-healing)

**The contract is the [`session-worker`](skills.md#session-worker) skill**, which every worker follows by invocation rather than by being told.
Do not restate any of it here or in a prompt.
What follows is only what that skill cannot know.

### This repo's deltas

- **The gate is `make check`**, and the fast prose gate is `make docs-gates`.
  Run `docs-gates` the moment prose is written rather than waiting on the ten-minute gate; `em-dash-check` and `md-reflow-check` are the two it catches that nothing else does until then.
  The sub-gates worth reading by name in `make check`'s output are `doc-links`, `queue-lint`, `queue-rules-check`, `plan-index-check`, `no-plan-refs-check` and `em-dash-check`.
- **Allocate every new Queue ID with `make queue-id TITLE="…"`**, never by hand — it searches for near-duplicates before it claims, and concurrent workers otherwise pick the same number.
- **A `flake` row is not deleted when it is fixed.** It moves to Deferred § Flake watch with a revive trigger, per `check-queue-rules.sh` rule 8.
  Match the rows already there.
- **The e2e lanes are exempt from "prove the gate ran".** Both are merge-group-only (Q675), so they never run on a PR and their absence there is expected rather than a skipped gate.
  Everything else follows [testing.md § Path-gated workflows](testing.md#path-gated-workflows-verify-the-heavy-gates-actually-ran).
- **No live cluster unless the prompt scopes the worker to one.** The GKE dogfood cluster is classified production and prod-guard denies unpinned mutating commands, so pin the target on every one.

### Primary: the pr-sentinel background watcher

[pr-sentinel](https://github.com/karlkfi/claude-pr-sentinel) is the watcher this repo uses, installed as a Claude Code plugin per that repo's README.
After a `gh pr create` or a PR-branch `git push`, its `PostToolUse` hook nudges the session to launch a `bash` watcher as a background task, and the nudge prints the real path every time it fires, so there is nothing to copy from this page.

The skill states the launch shape.
Two things about it are measured here:

- **`CLAUDE_PLUGIN_ROOT` is not set in the shell the Bash tool runs** (measured 2026-08-01; the other `CLAUDE_*` variables are present).
  So substituting it expands to `/scripts/pr-sentinel-watch.sh` and exits 127, which is loud and recoverable — while *setting* it somewhere would trade the loud 127 for a silent stall, because pr-sentinel's guard tokenizes with `shlex.split` and expands nothing, so the launch would still fall through to a prompt.
  An unattended worker waits there and its PR spends the rest of its life unwatched.
- **The knobs go in `.claude/settings.json`'s `env` block**, not in an inline `VAR=…` prefix, which costs the launch its three-token auto-allow.
  That is where this repo sets `PR_SENTINEL_TIMEOUT` to 6 h: the stock 1 h budget expires under a batch, where the heavy gates queue behind each other, and each expiry costs a `timeout` wake plus a relaunch the worker has to still be alive to perform.
  `PR_SENTINEL_WATCH_UNTIL` stays at the plugin default, `ready`, so a worker goes idle at green and the green-to-merged window falls to the dispatcher ([the post-`ready` gap](#the-post-ready-gap)).

Because the watcher wakes on **mergeable state** as well as checks, a sibling PR merging — which silently leaves this PR conflicting with no CI signal — is just another wake rather than a separate mechanism to run.
On a `conflict` wake this repo takes pr-sentinel's default `rebase` heal: `git rebase origin/main`, resolve, re-run `make check`, `git push --force-with-lease`.
Branches here are single-owner, so a rebase keeps history linear and costs nothing a squash-merge would not discard anyway, and branch-guard's default `strict` push policy auto-approves a force-push of the worktree's own branch, so this needs no prompt.

pr-sentinel also **denies** foreground CI polling — `gh pr checks --watch`, `gh run watch`, and hand-rolled `while/until … sleep` loops — via a `PreToolUse` hook, so a worker cannot accidentally pin its main thread.
Override for one legitimate poll with `PR_SENTINEL_OVERRIDE=<reason>`.

### Fallbacks

- **A self-managed background watcher**, the shape `session-worker` specifies.
  Here that means `gh pr checks <n>` and `gh pr view <n> --json mergeable`, healing with `git rebase origin/main`, `make check`, `git push --force-with-lease`, relaunch.
- **`/autofix-pr` cloud session, last resort.** It has been unreliable, it **cannot** react to merge conflicts (GitHub emits no webhook when the base branch advances), and it wakes on the PR **comment stream** — an indirect prompt-injection channel on a public repo, since anyone who can comment can plant text the agent then treats as instructions.
  Avoid it here; reserve it for cases where neither the plugin nor a background task is workable.

### The safety valve reaches the dispatcher, not the maintainer

If a PR cannot be made green after ~5 attempts, post a PR comment summarizing the blocker and stop.
A PR comment reaches the dispatcher, which reads the PR; it does not reach the maintainer, who reviews the body and the diff.

A check that fails on `main` too is not this PR's to carry, and a dispatch run is where that matters most: every worker is blocked at once, so the fix gets a PR of its own, [searched for before it is written](../../CONTRIBUTING.md#when-main-is-broken).

### The post-`ready` gap

`session-orchestrator` §7 assigns this window to the dispatcher and says why relaunching the worker's own watcher does not close it.
What is local is the watch itself:

```bash
scripts/agent/pr-mergeability-watch.sh <pr>
```

[`pr-mergeability-watch.sh`](../../scripts/agent/pr-mergeability-watch.sh) narrows the self-managed fallback to four fields, `state`, `mergeStateStatus`, `baseRefName` and `headRefOid`.
It never reads the PR body or any comment stream, so nothing a third party can write reaches the session that acts on its exit; `baseRefName` is a branch in this repository rather than authored text, and the watch refuses one that is not a plain refname instead of quoting it into the wake.
A second read, through `gh api graphql`, asks whether the PR is in the merge queue and for its latest `RemovedFromMergeQueueEvent`; the same boundary holds there, with the event's `reason`, timestamp and commit each refused unless they match a fixed shape.
What admits a field is whether its value can carry authored characters, not how few fields there are: `headRefOid` is an object name git computed from content, so an author chooses which commit and never which characters, and it is refused unless it is forty hex digits.
The base is read because the wake has to name a branch, and a stacked PR told to rebase onto `main` absorbs its own base into its diff (Q839).
It carries no CI output, so a batch of them does not fill the dispatcher's context with logs for failures the owning worker is fixing.

**The base is armed as well as read, because a stack's shape is not in any single reading of it.** GitHub retargets a PR whose base branch is deleted, so a child stacked on its parent's branch reads `baseRefName` `main` the moment the parent merges, as an ordinary PR does, and the difference shows only against the base the watch armed on.
Measured 2026-09-04 on `karlkfi/claude-bouncer`: three stacked children all read `main` at conflict time and all three carried `automatic_base_change_succeeded`.
That decides the remedy.
Where the parent squash-merged, its work is on the trunk as one commit the child does not descend from, so a plain `git rebase origin/main` re-applies the parent's commits: most drop or conflict, and one carrying a change the trunk no longer has comes back as the child's own, at exit 0.
The repair is `git rebase --onto`, which needs the parent's pre-merge head, and that head outlives the branch at `refs/pull/<n>/head` (measured the same day on six merged-and-deleted branches across two repositories, three of them sixteen days old).
So a retarget wake carries the `--onto` line, with the fork point named where one `gh pr list --head <old base> --state merged` read recovers it; that read fires once and admits two machine values under the same patterns.
Every conflict wake also carries the reading that permits its command, because a `--onto` from a wrong base replays nothing, reports no error and leaves a branch that looks rebased.

Four smaller rules of the watch, each with its reason:

- **`UNKNOWN` is not a conflict.** GitHub computes mergeability asynchronously and reports `UNKNOWN` while it does, so treating it as `DIRTY` would wake the dispatcher for every freshly pushed PR.
- **`BEHIND` wakes by default**, with the read that settles it in the wake, since only a strict required-status-checks rule with no merge queue blocks a behind branch; `--ignore-behind` keeps polling through it for a base where that read came back non-strict or queued.
- **The budget counts time the process spent sleeping, not wall clock**, so a stubbed sleeper advances it deterministically and the timeout is assertable.
- **An unrecognised flag is a usage error.** A watch launched in the background prints nothing where the caller is looking, so an ignored flag would read as armed.
  There is no `--head` to pass: the watch takes a PR number and pins to whatever head its first poll reads.

On `conflict` the dispatcher wakes the owning worker; the worker rebases onto the branch the wake names, re-runs the gate, pushes, and relaunches its own pr-sentinel watcher.

**`head_change` is the fourth exit, and it is the only signal a push under a green PR produces.** The Q956 re-vendor brought it: the watch arms on the first readable head and exits when a later poll reads a different one, because whatever was verified against the armed head is void and the PR stayed mergeable throughout, so nothing else moved.
A conflict outranks it, since the rebase a `conflict` asks for moves the head anyway and that signal regenerates.
A head that is not a whole object name is a reading not taken, so it arms nothing and fires nothing rather than being compared.
The wake prints both object names in full, because `gh run list --commit` matches the whole name and returns an empty list at exit 0 for a prefix, which reads as a commit nothing has run on.
Treat the exit as a re-arm rather than as the end of the coverage.

**Re-arm in the turn that reads the exit, then reconcile the live watches against the handed-off PRs.** Every exit but `closed` leaves an open PR unwatched, and the watch says nothing after the one report.
Measured on the 2026-11-01 run: about 15 re-arms across 11 PRs with one missed, so #2199 sat unwatched for about an hour, through #2196's merge.
The process table holds the live set:

```bash
pgrep -fl '^[^ ]+ [^ ]*pr-mergeability-watch\.py '
```

Every handed-off PR that is still open needs a line naming its number; arm one where it is missing.
The list is host-wide, so match the path as well as the number: another repository's watch for the same number covers nothing here.

**`dequeued` is the fifth, for the eviction that changes none of those fields.** A PR the merge queue removes stays `OPEN` and `CLEAN`, so the watch reads the queue itself and exits when a removal newer than its first reading appears, or when a PR it saw queued has left the queue on two readings in a row.
A removal whose reason is `merged` is the merge, and the next poll reports it as `closed`.
The wake names GitHub's reason and the merge-group commit the PR was removed at, and suggests a re-enqueue where the cause was not the PR's own change; here that suggestion is bound by [the merge model](#the-merge-model), so a re-enqueue still goes through `pr-requeue-eligible.sh`.
On the wake the dispatcher reads the merge-group run the report names, wakes the owning worker to heal and re-enqueue under that carve-out where one applies, hands the PR to the maintainer otherwise, and re-arms the watch.
Every report now opens with a `head:` line naming the whole object name the verdict was taken at.

**Choose `--timeout` by what the PR is waiting on.** The default, 21600 s, fits a PR whose CI or queue run is still going.
A PR handed to the maintainer waits on a person, and the default expires under it with nothing wrong: on the 2026-10-27 run eight such watches timed out over two days and were re-armed by hand about ten times.
Arm those with `--interval 300 --timeout 86400`, and re-arm on `timeout` while the PR is open:

```bash
scripts/agent/pr-mergeability-watch.sh <pr> --interval 300 --timeout 86400
```

**A `ready` names a pull request, never a revision.** pr-sentinel reports the PR number and its state, so a push during the watcher's sleep redirects what the verdict is about while the event still reads correct, green and unambiguous.
Measured 2026-08-18: a watcher launched on head `0d458d95` fired `ready` after the branch had moved to `2c2d14b4`, and nothing in the event named either SHA.
That is [the `--branch` filter's defect](testing.md#path-gated-workflows-verify-the-heavy-gates-actually-ran) one door over, and worse, because no flag makes it right.
Re-read `headRefOid` and confirm the runs on that SHA before acting on any `ready` that followed a push.

> **With no dispatcher, the window belongs to the worker.** A session started straight from a Q-ID has nobody to hand it to, and the assignment above silently addresses no one.
> Measured 2026-08-14: three PRs from one dispatcher-less session went `DIRTY` five times between `ready` and merge, `docs/STATUS.md` being the file every one of them touched.

### What the worker prompt adds here

`session-orchestrator` §2 lists what a spawn prompt carries and why restating anything else makes the chip list unreviewable.
Three of those land differently:

- **The model** is picked up front because a fresh worker has nobody to ask.
  Mechanical work runs fine on a faster model; anything touching the concurrency core, admission, or a security default warrants the strongest one, because the dispatcher's scope review is the only gate before a human sees it.
- **An unmeasured claim in a prompt is the expensive kind.** Q805's chip forwarded the row's "all three fail closed" as fact and drew an instruction from it, not to change what the checker decides; the worker's first measurement found one probe failing *open*, on the call immediately before `gh pr merge --squash`.
  Mark an unverified claim as unverified, or leave it out.
- **Say what an overlap means.** When several workers will touch one large doc, say so **and** say what to do about it: *read the other PR and say what it claims*, never *re-scope this change*.
  A worker who shrinks a good change to dodge an overlap reports that as scoping rather than friction, so it never reaches a friction report and cannot be found retrospectively.
  History of the retired `gh pr create` guard: across one batch it drew five overrides, each recorded with a reading, one of which caught a cross-PR contradiction nothing else would have.
  Nothing says this at `gh pr create` any more, so the prompt is the only place a worker hears it.
- **A contention list has two silences, and a worker reads both as clearance.** The first is scope: a file you never swept is indistinguishable from one you swept and found clear, so close the list rather than ending it ("X and Y are contended, nothing else is open"), and say it covers direct paths only.
  The second is time, and it is the one a stamp does not cover: the batch itself creates contention while it runs.
  Measured 2026-08-19, a list telling the Q904 chip that nothing else in the batch touched `CHECK_FAST_GATES` was true when written and false within the hour, because Q899's worker added a gate its row never mentioned.
  That chip re-derived rather than trusting the relay and found a fourth hunk the dispatcher had missed, `unit-test.yml`'s `needs:` line, which a second PR adding a CI job conflicts with by construction.
  So name the files, say what the sweep covered, and tell the worker to re-take it before it edits and before it pushes.
- **A contention list has a third silence, and it is the gates.** A sweep answers which other branch edits your files.
  It cannot answer which gate that *judges* your files just changed semantics, and a merged gate change voids a worker's green with no line of its own diff different.
  Measured twice on 2026-08-21, both against [#1681](https://github.com/actions-gateway/github-actions-gateway/pull/1681)'s em-dash ratchet: two branches that passed the old whole-file ceiling failed the new diff rule after rebasing, neither having edited the file whose count moved.
  Both were caught only because the spawn prompt named the gates in each branch's blast radius and said to read them by name, so treat that list as a required field of the prompt rather than a courtesy.
  Mechanism: [testing.md](testing.md#the-status-you-report-is-a-claim-too).

**Keep the slash invocation**, and read the `<command-name>` marker it records as a set — `{"/dispatch-worker", "/session-worker"}` — because sessions dispatched before the skill was renamed carry the old spelling and stay valid.

> ```
> /session-worker Q664 — Opus 5. Verified 2026-08-04: the reap wait at
> worker_lifecycle_test.go:187 times out with two pods still listed. Do NOT
> raise the timeout; decide test-bug vs reaper-bug on evidence. Q666 is in
> flight adding the failure dumps this needs.
> ```

## What selection costs, measured here

`session-orchestrator` §5 states the general shape: parallelizability, spacing and size all bias a batch away from the top of the Queue, so a cleared batch is evidence about what parallelizes rather than about what mattered most.

The size bias is the largest and the only one measurable from the transcripts.
Rows worked by dispatched sessions were 79% `S` and 20% `M`; rows worked by hand were 57% `S` and 41% `M`.
That single bias is enough to explain why a dispatched session costs about 0.61× a manual one: it runs 0.77× the turns at 0.79× the tokens per turn, and a smaller task produces both, since fewer files to touch means fewer turns and less new context cached per turn.
Measured from the session transcripts over 2026-07-26 to 08-16.

Two caveats on those figures: a brief can name more than one Q-ID, and a manual session only enters the comparison when its opening names a row, which excludes exploratory work that never had one.
Both push the same way, so the gap is a floor rather than a point estimate.

### What the release theme means here

`session-orchestrator` § What is this batch for? asks for the theme before selecting anything, and splits it into a *ceiling* that excludes and an *emphasis* that sorts.
Both halves resolve to something this repo has already written down, so neither is invented per run.

**The ceiling is post-1.0 SemVer, and [release.md § Patch releases and backports](../operations/release.md#patch-releases-and-backports) is this project's statement of it.** The skill defers the question to the versioning scheme rather than hardcoding one; here a patch is bugfix-only, so a `feature` row is off-ceiling for a patch and a breaking change is off-ceiling for a minor.
That page also carries the exception the skill says selection must never volunteer: the fix goes to a `release-X.Y` branch cut from the tag, which costs a branch decision and a second release.

**A scoped release states its own ceiling durably, so read it rather than asking again.** The skill holds the theme for the run and writes it nowhere, which is right for an emphasis and does not describe what happens here once a release is scoped: the ceiling is already recorded as a plan doc plus the `X.Y-gate` labels naming what the tag waits for ([the scope ledger](maintaining-backlog.md#cutting-a-release-the-scope-ledger)).
A `-gate` row that the stated theme would exclude is the disagreement the skill says to report once and proceed through, not something to resolve silently.

**The emphases that recur here**, which are the candidates worth offering with their counts:

- **Parity work**: v1/v2, classic/scale-set, ARC parity for 1.6.
  These cut across versions, so the emphasis is the only thing that names them.
- **The cleanup tail**: `debt` and `retro` rows, when the aim is work that does not affect users.
- **Release harness**: the CI, test, docs and dogfood work that blocks a tag without being what anyone upgrades for.
  A version number cannot express this one, which is why [a gate label answers two questions](maintaining-backlog.md#a-gate-label-and-its-roadmap-bullet-are-two-commits-and-the-first-one-is-red) and only its `feature`/`security` half owes a roadmap bullet.

## The merge model

Both skills state it: auto-*fix* is delegated to each session, and a request to go faster is a request to shorten everything **before** the merge.
Who merges is declared in [`.claude/merge-posture.md`](../../.claude/merge-posture.md), which `session-orchestrator`'s smart review mode reads.
It grants the dispatcher a standing merge (`merge: agent`) and lists under `human-review` what still goes to the maintainer: API and CRD changes, anything judged security, performance, interface or architecture, `feat` and breaking titles, the pages a released version of the website publishes, design docs, and the root docs.
The mechanics here:

- **The merge queue is the mechanical half, not a delegation of the gate** (active on `main` since 2026-08-03; see [merge-queue.md](../plan/archive/merge-queue.md)).
  Entering the queue is the merge: the queue validates the candidate merge result, including the union with whatever is ahead of it, kicks a failing entry back to its PR, which pr-sentinel surfaces to the owning session, and lands the rest.
  It arbitrates green-ness, freshness, and the jointly-red case.
  It does **not** decide whether a change should land; the enqueue does, so who may enqueue is the whole merge policy.
- **The dispatcher may make a first enqueue only for a PR the posture routes to it.** `merge-posture.py --route actions-gateway/github-actions-gateway <pr> --head=<sha>`, in the skill's `scripts/`, prints `agent` or `maintainer` for that head.
  `--head` is required and is the full SHA the enqueue is pinned to; without it the script prints usage and exits 2, which is no route.
  GitHub updates a PR a moment after a push, so run the route in a later call than the push: while GitHub still holds another head the script exits 2 and names it, and the answer is to run it again, not to enqueue.
  An `agent` answer also names the classes it cannot read off paths, and the dispatcher judges the diff for each; any yes routes the PR to the maintainer.
  A PR routed `maintainer` is enqueued by the maintainer from the PR's web UI, after their review.
  Workers never make a first enqueue, whatever the route says.
- **The enqueue is the `enqueuePullRequest` mutation, pinned to the head that was routed.** `gh pr merge` cannot enqueue, because it routes through `enablePullRequestAutoMerge`, which this repository forbids (`allow_auto_merge: false`), so every form of it fails `Auto merge is not allowed for this repository` (re-measured 2026-09-04 on gh 2.100.0, with all nine required checks green, so it is not the documented fallback for unfinished checks).
  The mutation works under that setting (`gh api graphql`, measured 2026-09-04 on #1843-#1846).
  Pass `expectedHeadOid` as the head the route read, so a push between the two is not enqueued under it.
  The schema describes the field only as "the expected head OID"; that a mismatch refuses the enqueue, as the same field does on `mergePullRequest`, is not yet measured here: `gh api graphql -f query='mutation($pr:ID!,$oid:GitObjectID!){enqueuePullRequest(input:{pullRequestId:$pr,expectedHeadOid:$oid}){mergeQueueEntry{position state}}}' -F pr=<node id> -F oid=<routed head SHA>`.
- **One carve-out: restoring an enqueue the maintainer already made** (Q692).
  A worker may rebase and re-enqueue **only** when [`scripts/agent/pr-requeue-eligible.sh`](../../scripts/agent/pr-requeue-eligible.sh) says so, which requires a prior human enqueue, an open non-draft PR, no current queue entry, and a rebase whose conflicts fall solely in the merge-driver-owned files.
  That is three calls, not two: `--assess` before the rebase, `--rebased` once the rebase is pushed, and `--confirm` after CI is green.
  The middle one is what re-measures against the commit the rebase produced, so skipping it leaves `--confirm` waking on a head the assessment never looked at.
  A conflict anywhere else changes what was reviewed, so it wakes the maintainer instead.
  It is a script and not a rule in a prompt because the decision is four checks against two APIs plus a merge probe, re-derived on every eviction: prose gets it wrong silently, and the failure is an unattended merge of something nobody read.
  A read the checker could not take is a third answer, not a refusal: it exits 2 naming what it could not measure, because a `gh` failure otherwise reads as a measured "not OPEN", "not queued", or "nobody enqueued it", and that reason is what a later reader has instead of the eviction.
- **`ELIGIBLE` is the authorization, not the mechanism.** Once the verdicts pass, the re-enqueue runs through the same mutation as a first enqueue.
  Report the verdict and its `measured:` line either way, so the decision is auditable; hand the re-enqueue to the maintainer whenever either verdict fails.
  The script never permits a *first* enqueue; that is the posture's to grant, and only to the dispatcher.

## Concurrency and contention

**`gh pr list` cannot see a branch pushed before its pull request exists**, so a contention brief built from it reads as a closed list and is not one.
Measured across the 2026-08-18 batch: three separate briefs cleared a file an unmerged branch was already editing, and a worker's own sweep caught each one rather than the dispatcher.
Derive contention from the remote refs and keep the PR list as the weaker second opinion:

```bash
for b in $(git branch -r --format='%(refname:short)'); do
    git diff --quiet "origin/main...$b" -- <path> || printf '%s\n' "$b"
done
```

Fire it at a known-contended path first: a sweep that never matched and a sweep that found nothing print the same thing.
A branch with no merge base exits non-zero and reads as a false hit, which is what `origin/gh-pages` does here (Q934).

**The two instruments are complementary rather than ranked.** The sweep finds every branch that touches the path, which is a superset; the PR list says which of them is in flight.
An unmerged branch carrying commits but no open PR is normally abandoned residue rather than contention, and this repo keeps those deliberately.
Measured 2026-08-18 on this page: the sweep returned eight branches where `gh pr list` returned none, and all eight were stale.

**Both instruments are blind from a worker's first commit to its first push**, which for a wave dispatched together is most of the run.
The remote refs the sweep reads do not exist yet and the PR does not either, so a brief built at dispatch time clears a path a sibling is already editing and nothing reports it until the push.
Sessions on this machine share one clone, and `refs/heads/` is shared across every worktree of it, so the local branch list sees a sibling from its first commit with no push and no network:

```bash
git for-each-ref --sort=-committerdate \
    --format='%(committerdate:relative)%09%(refname:short)' 'refs/heads/claude/*' |
  head -20
```

Read each candidate's files with `git diff --name-only origin/main...<branch>`, and settle whether it is live with `gh pr list --head <branch> --state all`, one call per branch.

**Do not drop the merged ones with `git merge-base --is-ancestor`.** This repo's ruleset merges with `SQUASH`, so a merged branch's commits are orphaned and it is never an ancestor of `main`: measured 2026-09-04, 990 of 1,153 local `claude/*` branches fail that test and most of them are merged.
The test works only where branches are fast-forwarded or rebase-merged, and it fails toward calling merged work live, which is the direction that manufactures contention.
The per-branch PR query is the discriminator for both this and the window trap below, and it separates the three states the sweep has to tell apart: merged, open, and never had a pull request at all.
That last one is the only live case, and reading "no *open* PR" as "spent" is what skips it.

**Filter by recency or the instrument is unusable here.** Worktrees are kept deliberately, so the raw list is mostly spent branches: measured 2026-09-04, 1,153 local `claude/*` branches.
Windowed to the last six hours it returns 16, and the per-branch query splits them 8 merged, 1 open, and 7 with no pull request at all.
Only that last class can be pre-push work in flight, and it still holds abandoned scratch branches, so read their diffs before treating one as contention.
Without the window the same split costs a GitHub call per branch across all 1,153.

**A missing remote ref does not mean a branch was never pushed.** `deleteBranchOnMerge` is on here, so a merged branch loses its remote ref too, and 7 of the 8 merged branches in that window have none.
The push question is answerable only alongside the PR state, never from the ref alone.

**A `gh pr list --limit N` join reports the window, not the repository, and fails toward manufacturing work.** Joining a branch list against one bulk PR query flags every branch whose PR fell outside the window as having no PR at all, which reads as live unattached work and sends a run investigating merged branches.
Measured 2026-09-04: `--state all --limit 500` returns exactly 500 rows reaching back to #1348 against a repository at #1848, so any branch whose PR is numbered below that reads as PR-less.
The discriminator is per-branch, `gh pr list --head <branch> --state all`, which is bounded by the branch rather than by the window.


**Take the concurrency cap from the machine**, not from a constant:

```bash
scripts/agent/local-throttle.sh workers
```

It returns the smaller of what RAM and physical cores allow, under a ceiling of 12.
A worker costs one Claude Code session (measured 0.43 GB mean / 0.60 GB peak resident) plus a share of the gate — and the gate share is already bounded by the [2-slot semaphore](testing.md#resource-auto-throttle-on-gui-dev-machines) however many workers exist, so each extra worker costs the session alone.
On a 128 GB machine that leaves room for ~138 sessions, which is why the ceiling, not the hardware, is what answers there.

**Above the ceiling the constraints are not local** — dispatcher review throughput and GitHub Actions concurrency — so going higher is a judgement call you make and set with `GAG_DISPATCH_WORKERS`, not something the machine can measure for you.
The hardware terms still bind downward: a 16 GB laptop gets 1.

**A stream is defined by the *docs* a change touches too, not just its code.** The skill states the rule; the instance worth carrying is that every agent-hook change edits the same six-bullet hook list in `CLAUDE.md`, so two hook tasks on different hook files still collide there by construction.
Q624 and Q665/Q668 ran as separate streams on that reasoning and conflicted twice, once on `CLAUDE.md` content.

### Run the local gate in the background, not on the critical path

`make check` is the biggest single block of a worker's wall clock, and under a batch most of it is *waiting*.
Its four heavy phases (`build-tags-check`, `api-fields-check`, `lint`, `cover-check`) each take one of **2** machine-wide slots ([resource auto-throttle](testing.md#resource-auto-throttle-on-gui-dev-machines)), so whenever a 6-worker batch is in those phases, four of the six are queued.

**How much that costs is a property of the machine, and the two we have measured differ by an order of magnitude.** A cold gate is dominated by `cover-check`: ~19 of ~21 min on the small dev machine the original baseline was taken on, but **102 s end-to-end** on the M5 Max replacement (18 physical cores, 128 GB) with a fully cold build cache and no slot contention ([measurements](../plan/archive/local-gate-throughput.md)).
Take your own number before reasoning about the wall clock; the rule is right either way, but on a wide machine its payoff is seconds rather than the better part of an hour.

The confirming run `session-worker` §3 requires is cheap here for a specific reason: the gates that validate the doc and backlog work done while the first run was going — `queue-lint`, `queue-rules-check`, `doc-links`, `plan-index-check`, `no-plan-refs-check`, `shellcheck` — are the *fast* gates, which take **no** heavy-build slot and run concurrently.
Only the four heavy phases re-queue, and they are cache-warm.
A *code* change during that window is what voids the head start, and here that means anything the gate compiles or lints: a `scripts/*.sh` or `Makefile` edit counts, not only Go.

The first run fails if anything changed under it, so read its log for what the gates themselves said, and take the verdict from the confirming run.

A queued run reports itself now, so a background gate's log distinguishes "queued" from "hung": a heartbeat every 30 s (`==> waiting for a heavy-build slot (2 in use, queued 90s)...`) and a `==> heavy-build slot acquired after Ns queued` line on admission.

**Why not stagger the workers' gate starts instead?** Staggering re-orders arrivals at a fixed-throughput server; it adds no service capacity, so the batch's aggregate queue time is unchanged, and holding a worker back while a slot sits idle is strictly worse than letting the semaphore admit it.
The one mechanism a stagger could offer — let one worker warm `GOCACHE` before the rest start — is already delivered by content-keyed caching (`-trimpath` made even the test-result cache path-independent), which does not care about arrival spacing.
And `make check` takes a slot three separate times, releasing between phases, so whatever spacing you set at *t=0* is gone by the second acquisition.
Backgrounding does not reduce contention either — it stops the queue time from being *dead* time, which is the part that was actually costing the batch (Q376).

### The dispatcher owns assignment, not coordination files

The real need is preventing two workers from implementing the **same** backlog item — an *assignment* problem — not keeping `docs/STATUS.md` out of worker hands.
Each worker removes its own completed row in its own isolated commit, so PRs stay self-contained and the Queue stays current as they merge.

**Self-healing absorbs the resolution, not the cycle it costs.** Queue rows are one file per item, so two workers deleting their own rows never touch the same lines.
Four shared registry files still take edits from many PRs, each routed in `.gitattributes` to a [merge driver](maintaining-backlog.md#the-merge-drivers-resolve-registry-rows-by-key-not-by-line-position) that resolves by entry key: `scripts/README.md` (a row for every gated script), `mk/gate-lists.mk` (an entry for every gate), `docs/plan/README.md` (a row for every plan) and `docs/roadmap.md` (a bullet deleted when its item ships).
The drivers are per-clone `git config` (`make merge-driver`), so they never run on GitHub: the mergeability read behind `mergeStateStatus` and the merge queue's candidate build both take the plain three-way merge, where two edits to adjacent rows of one table conflict.
That server-side half is the expensive one.
A PR that is merely *behind* costs nothing, while a `DIRTY` one must rebase and force-push, and the force-push restarts the whole CI cycle whatever the driver did locally.

**So space the assignment: never hand one wave two items that will edit the same registry file.** Before assigning, list which items touch each of the four: a new gated script adds a `scripts/README.md` row (`check-script-docs.sh` fails a gated script without one) and a new gate usually adds a `mk/gate-lists.mk` entry; a new plan adds a `docs/plan/README.md` row; shipping a roadmap item deletes a `docs/roadmap.md` bullet.
The second item of a pair waits for the first to merge, or the dispatcher accepts one rebase and says so in the worker's prompt.
Re-read `.gitattributes` for the routed paths rather than trusting this list.
Measured 2026-08-14 against a then-single-table Queue, merged driverless in a fresh repo: adjacent deletions conflict, the same two deletions one row apart merge clean, and a new row inserted directly above a deleted one conflicts too.
The control arm is the pair re-run with the driver configured, which resolves, so the probe measures the missing driver rather than the file.
Serializing the batch reaches the same place by idling every worker but one, so spacing is strictly cheaper (Q807).

## Coordination channels

Sessions coordinate by exchanging deliberately published state, never by reading one another's transcripts.
`session-orchestrator` §8 lists the channels.
The measurements taken here are about what a message may carry:

- **A message does reach an idle worker and drive a turn**: measured 2026-08-11, two trials, 16 s and about 20 s from send to read, the second after 25 to 35 minutes of idle with no other event in the turn.
  Its **timing** is what is not guaranteed, so it carries wakes and nudges, never a deadline.
- **A finding about another session's PR goes to that session, not to a comment on the PR.** The delivery measured above is the reason: a message drives a turn in the session that can act, and a comment is a notification nobody is obliged to read.
  [The safety valve](#the-safety-valve-reaches-the-dispatcher-not-the-maintainer) is not a counterexample; a stuck worker comments on *its own* PR precisely because the dispatcher is already reading it.
  Measured 2026-09-16 on [#1954](https://github.com/actions-gateway/github-actions-gateway/pull/1954): an independent review found a test whose fixture could not discriminate the mechanism the test was named for, and routing it to the author session put the fix and a second test on `main` in the same merge.
  A comment thread would have outlived the PR without changing it.
  The maintainer's standing instruction, given 2026-09-16, is to message the session rather than comment.
- **A message describing repo state carries its own expiry, or it arrives wrong.** Measured 2026-08-09: a message asked a session to rebase onto an open PR's branch, that PR merged before the session acted, and the instruction had to be chased with a correction.
  "Rebase onto X, or onto `main` if X has already merged when you read this" costs one clause and needs no chasing.
- **A message asserting a mechanism carries its measurement, or says it has none.** Q805's worker, having spent its session correcting the unmeasured claim [its own chip forwarded](#what-the-worker-prompt-adds-here), then sent the dispatcher an unmeasured mechanism of its own that a third session refuted inside the hour.
  The asymmetry is the tell: a claim is easy to hold to the standard in the file you are editing and easy to drop in the message you are sending, though only the message gets acted on with no diff to review.
- **A dispatcher's error reaches further than its correction, so the dispatcher owns the census (Q1010).** A framing written into a spawn brief propagates to every artifact the worker touches; the correction that follows reaches the one sentence its author is looking at.
  The two travel at different rates, which leaves a corrected claim looking closed while its copies stand.
  Measured 2026-08-27 on [#1753](https://github.com/actions-gateway/github-actions-gateway/pull/1753): a brief asserted that Phase 2's validation batched onto Phase 3's dogfood session, which was wrong and reached three files: a plan doc's status header, the plan index's row, and a `deploy/` README the worker wrote *from* the brief.
  The worker corrected the framing where it had been raised and reported the class closed, in good faith; re-reading the remote head found all three original sites still wrong.
  The census belongs to the dispatcher because the dispatcher is the only party that knows every place the brief was sent.
- **A census over the worktree is a floor, not a total.** The eventual count on #1753 came to six once two artifacts no tree walk reaches were included: the backlog row, and the commit message.
  A PR body is the third of that class and the one no gate in this repository reads.
  On [#1754](https://github.com/actions-gateway/github-actions-gateway/pull/1754) an overstated sweep claim in a PR body had itself reached the backlog row and an architecture doc, and a fabricated attribution in the same body was found by a stood-down takeover rather than by its author or its reviewer.
  Grep the tree, then name the off-tree artifacts by hand.
- **A maintainer decision relayed through a session is not something the receiving session can act on.** The two rules above are about claims that can be re-derived: state goes stale, a mechanism can be measured again.
  A decision cannot.
  It has no measurement behind it by construction, so the receiving session has no way to confirm it and no account to give if it turns out to have been garbled, superseded, or never said.
  Measured 2026-08-16: a session was told "the table layout is dead, it is going to the per-item store" as grounds for changing what `maintaining-backlog.md` documents.
  It was a real decision, accurately relayed, and still the wrong input — the repo showed a draft, dirty PR whose own Queue row was not on `main`, which is what the docs may describe.
  So a session may forward what it measured, and may say a decision was taken, but a change to repo docs, `CLAUDE.md`, or config waits for the maintainer to say it directly.
  Measurements travel between sessions; decisions do not.
- **A message to a session that has not reported to you is a question, never an instruction.** A worker's first report is what establishes who owns its PR, and nothing covers the window before it, so an instruction sent into that window arrives from a stranger.
  Measured 2026-08-21: two sessions outside the batch received a stand-down aimed at that window and were saved by checking it rather than obeying it.
  A *started* chip cannot be withdrawn at all, so where there is nobody to ask the rule has to hold mechanically: a session taking over another's branch pins `git push --force-with-lease` to the head it observed, and a collision with the real author then fails instead of clobbering.
  Measured 2026-08-27: a takeover ran for forty minutes after the dispatcher had established that its premise was false, rebasing and producing a complete local fix before it surfaced.

### What we deliberately don't build (and why)

This was investigated end to end; recording the conclusions so they are not relitigated:

- **No file-based mailbox.** A shared maildir adds worktree + workspace-guard friction (out-of-worktree writes prompt unless allowlisted) and duplicates what `list_sessions` + `send_message` already do.
- **No SQLite claim table.** Atomic claim only matters if workers *pull* tasks.
  In the dispatcher-assigns model the spawn decision is the claim, so none is needed.
- **No comms daemon (e.g.
  Agent Mail).** Evaluated; it adds a durable inbox, file reservations, and a TUI, but the coordination pattern that actually occurs (state polling + spawn + self-healing + rare nudge) is already covered by built-ins, and a daemon does not address the one real gap below.
- **The residual gap, accepted as rare:** knowing *why* a worker is slow or stuck needs reading its private output, which is gated/awkward (`list_sessions` shows *that* it stalled, not *why*; `search_session_transcripts` requires approval).
  This is infrequent enough to handle with a manual look when it happens rather than standing up infrastructure for it.

## Conflict policy

Healing is the worker's job — the dispatcher only steps in when a worker is gone or stuck, resolving doc-only conflicts directly and sending semantic ones back to a resolve chip.
`session-orchestrator` §9 states the principles.
Everything below is what measuring them here produced.

### The heal destroys the evidence, so the wake records it

A rebase is the fix and the erasure at once.
Afterwards the branch merges clean, so `git merge-tree origin/main HEAD` reports no conflict whatever the eviction was about.
Ask later why the PR was evicted, or whether the worker and the dispatcher saw the same thing, and there is no answer left to read.
That is not hypothetical: a dispatcher's post-hoc read once contradicted a worker's contemporaneous `--assess`, and by then neither could be confirmed (Q810).

[`pr-requeue-eligible.sh --assess`](../../scripts/agent/pr-requeue-eligible.sh) runs before the rebase and appends what it measured to `tmp/requeue/<pr>.verdict`: the two commit OIDs it merged, and the paths that conflicted.

[`--rebased`](../../scripts/agent/pr-requeue-eligible.sh) runs once the rebase is pushed and re-binds that record to the commit the rebase produced, requiring the new merge to come back clean: healing the branch is what the rebase was for, so a conflict against the current base means it is unfinished or the base has moved under it again.
It carries the eviction's own conflict set and OIDs forward rather than overwriting them, so the contemporaneous measurement above survives the re-binding.
`--confirm` then requires the live head to equal the head the last record names, with no exception, which is what makes a force-push or a fixup landing after the rebase wake instead of riding through.
The base is compared as a branch *name* throughout, because a retarget is the only base change that invalidates the measurement; the base commit advancing is normal here and deliberately not a refusal.

**It captures on an ordinary `DIRTY` wake too, which it did not always do.** The eligibility checks used to run ahead of the probe, and the first of them is whether a human has ever enqueued the PR.
A worker healing its own not-yet-enqueued PR is the common case and fails that check, so `--assess` refused and recorded a verdict carrying no OIDs and no conflict set: the measurement the capture exists to preserve, lost on exactly the wake that prompted it (Q814, hit independently by two workers on 2026-08-12).
The local probe now runs first and the paginated timeline read stays behind the checks, so the cheapest-first intent survives and the record carries the OIDs either way.

### Probing a merge without the driver

- **`-c merge.<name>.driver=false` does not emulate a driverless merge, it fabricates conflicts.** The value is a *command line*, so `false` runs `/usr/bin/false`, which exits non-zero, and git records a conflict for every driver-owned path both sides touched without ever attempting the built-in three-way merge.
  `true` and other no-ops fail the opposite way: they exit 0 having written nothing, so the merge silently keeps *ours* and every probe reads clean.
  Measured 2026-08-12 against GitHub as the control, on two PRs it reported `CLEAN`: `driver=false` gave `rc=1`, `driver=true` gave `rc=0`, and a bare clone with no driver configured gave `rc=0`, matching GitHub.
  There is no `-c` form that unsets a driver, so a clone that has run `make merge-driver` cannot answer this question at all.

- **Ask GitHub whether a branch is dirty, and use a driverless clone only for the conflict set.** `gh pr view <n> --json mergeStateStatus` is the server's own verdict rather than a model of it, and it costs one call.
  When you need the *paths* rather than the verdict, take them where no driver is configured:

  ```bash
  git clone --quiet --bare . /tmp/nodrv        # or any clone that never ran make merge-driver
  git --git-dir=/tmp/nodrv fetch --quiet "$(pwd)" <base_oid> <head_oid>
  git --git-dir=/tmp/nodrv merge-tree --write-tree <base_oid> <head_oid>
  ```

  [`pr-requeue-eligible`](../../scripts/agent/pr-requeue-eligible.py) used the `driver=false` form under a comment claiming to measure "what the merge queue will see".
  It did not; it measured which driver-owned files both sides touched, a superset, which is conservative for its own `ELIGIBLE` rule but a false positive every time a branch and `main` both touch `docs/STATUS.md` if read as "does this branch need a heal".
  It now derives the owned paths and the driver names from `.gitattributes` instead of the two hand-kept arrays it carried, so a stale list can no longer under-report, which is the direction that would let an unattended enqueue through.

  Two further traps made the `-c` form look like it was working, both measured 2026-08-12 and both silent.
  **A misspelled driver name fails open**: git ignores the unknown config key, runs the real driver anyway, and exits 0, so a probe written against a guessed name (`merge.status` for `docs/STATUS.md`, whose driver is `backlog`) produces byte-identical output to no probe at all.
  Together with the fabricated conflicts above, that is a probe whose two spellings are wrong in opposite directions and neither of which is ever an error.
  **The driver writes to stderr**, and its advisory line names the file it resolved, so a reader scanning the combined output for a path finds one and reports a conflict list assembled from chatter that says the opposite.
  Read the stage lines only (`^[0-9]{6} <sha> [123]`) whichever way you probe; a run with no conflict prints the merged tree OID and nothing else.

### Reading a verdict, and what it is a verdict about

- **`mergeStateStatus` lags a force-push, so pair it with the head OID.** The branch ref updates immediately and the PR object does not: measured 2026-08-12, `git ls-remote` showed the new head while `gh pr view` still returned the *superseded* OID with `DIRTY` for minutes, and pr-sentinel read it in that window and fired `conflict` on a branch that was already healed.
  Ask for `headRefOid` alongside the status and compare it to `git ls-remote origin refs/heads/<branch>`; differing OIDs mean the verdict is about something you no longer have, so re-read rather than act.
  **`UNKNOWN` with *matching* OIDs is a third case**: the read is fresh and GitHub is still computing.
  Rebase anyway rather than waiting, because a no-op rebase costs nothing and acting on an uncomputed field costs a cycle — the asymmetry decides it, not the field.

- **`HEAD` is not the PR's head, and a probe that reads it answers about the checkout instead.** Take the head from `gh pr view --json headRefOid`, and fetch `refs/pull/<n>/head` when the clone does not hold that commit: a dispatcher assessing a worker's PR never has the branch, and a worker's own local commits run ahead of what it pushed.
  Measured 2026-08-12 on the shipped checker: `--assess 1438` then `--assess 1447` from one worktree returned byte-identical output at exit 0 `ELIGIBLE`, because neither run looked at either PR.
  The failure is silent in the direction that matters, since a checkout that merges clean then reports `ELIGIBLE` for a PR whose own head conflicts in code, which is the one case the whole policy exists to hand back (Q834).

- **`baseRefName` is the merge target, not what a stacked branch sits on (Q1033).** Nothing in `gh pr view` answers the second question, and the two fields that look like they do are both descriptions of the first.
  Measured 2026-08-29 on [#1795](https://github.com/actions-gateway/github-actions-gateway/pull/1795), stacked on #1794: `baseRefName` was `main` and `baseRefOid` was `ef29e336f`, which is `origin/main`'s head rather than the parent branch's, while the branch actually sat on #1794's tip `42a94729c`.
  A reviewer read `baseRefName: main` and reported the branch as rebased onto main; it was still stacked, carrying all nine commits including the parent's.
  Widening the read to `baseRefOid` does not repair it.
  It returns a second description of the merge target, and a plausible SHA, so the mistake survives the correction.
  Only ancestry answers it: `git merge-base --is-ancestor <parent-branch> <head>` is the whole check.
  This is [the same shape as the CI instance](testing.md#path-gated-workflows-verify-the-heavy-gates-actually-ran), and the pair sharpens what makes it dangerous: each field equals the right answer *except* in the one case that makes anyone ask.
  `baseRefName` is correct for every unstacked PR and diverges exactly when there is a stack, so a long history of the shortcut being right is not weak evidence for it, it is none, because the shortcut is only ever exercised where it holds.

- **A ref pair is not a measurement**, because both refs move.
  The OIDs make the probe re-runnable: `git merge-tree --write-tree <base_oid> <head_oid>` re-derives the same conflict set from the objects at any later time, so a disagreement is settled by re-running it rather than argued from memory.
  That command is printed as well as recorded, which is what puts it in the session transcript the worker reports from.

- **A `WAKE` refusal is recorded, and so is a probe that could not run.** The shell predecessor wrote a third verdict, `UNMEASURABLE`, for the second case; the Python vendored at Q889 dropped it, so an absent record meant either that the assessment never ran or that it ran and could not measure, and the file could not tell you which.
  That was filed upstream as [claude-skills#129](https://github.com/karlkfi/claude-skills/issues/129) rather than patched here, because an unmodified vendor is what keeps the next fix a clean overwrite, and the Q956 re-vendor is that fix arriving, so `UNMEASURABLE` is back and an absent record now means the assessment never ran.
  `--confirm` fails closed either way, since neither is `ELIGIBLE`.
  Records accumulate and the last one governs, which keeps a refusal that short-circuited before probing from erasing the measurement an earlier one took.
  An `UNMEASURABLE` record carries whatever had been measured before the read failed, so a queue or timeline read that dies after the merge probe still preserves the conflict set the rebase is about to erase.
  That trade has an expiry, and [skills.md § Vendored from the skills repo](skills.md#vendored-from-the-skills-repo) records where it stands: this file is still an unmodified vendor and `make vendored-skills-check` holds it there, while `queue.py` is the one declared fork, so a fix there is a re-vendor rather than an overwrite (Q890, Q956).

- **It is not a registry.** `tmp/` is gitignored and session-local; nothing reconciles it and no gate reads it.
  It is evidence for whoever asks, and it expires with the worktree.

### Driver-owned does not mean auto-resolving

**It means resolved *by key*.** A keyed merge still conflicts when both sides change the same key, and [`devtools/git/keyedrecords`](../../devtools/git/keyedrecords) refuses rather than guessing in three enumerated cases: changed differently on both sides, deleted on one side and changed on the other, and the same new ID added on both sides with different text.
It leaves ordinary conflict markers by design, because a wrongly resolved row loses backlog state while a marker costs a minute.
Measured 2026-08-12: two PRs edited the same two rows of the `scripts/README.md` registry, and the script-index driver refused the file while the backlog driver resolved `docs/STATUS.md` alongside it, in the same rebase.
So "the conflict is confined to the driver-owned files" answers who owns the resolution, not whether one is needed, and a plan resting on the rebase coming out clean has to survive the case where it does not.
Resolve a keyed conflict by keeping **both** sides and verifying each survives, not by picking one; two sides changing one row usually means two facts about it, not a disagreement.

### The two overlap measurements, and what each settles

- **"Same file" and "different sections" both predict badly; diff context is what decides.** Measured 2026-08-12 on one file in one batch: two edits to adjacent rows of a Markdown table conflicted, while two edits to sections 180 lines apart rebased as a pure line offset.
  A dispatcher reasoning from "they touch different cells" got the first one wrong and would have got the second one right by luck.
  Measure the pair rather than predicting it, and say which you did when you tell a worker.
  Q862 once moved that measurement into a `gh pr create` guard comparing changed line ranges; the guard is retired ([CONTRIBUTING.md](../../CONTRIBUTING.md#re-check-concurrent-work-before-opening) says to run the comparison by hand), so the dispatcher takes it before assigning and the worker again before opening.

- **A clean merge proves the absence of a textual conflict and nothing else.** Measured 2026-08-12 across one batch: three open PRs asserted about a thing called "quota", carrying two referents between them, a Kubernetes `ResourceQuota` tenant cap in two of them and a global, project-wide GCE CPU limit in the third.
  A keyword scan reads a single collision across the three where there are really two referents.
  A topic-level glance happens to group them correctly, because the two sharing a referent are also the two competitor-analysis PRs, and that is the more dangerous result: the grouping is a coincidence of this batch, and a method that succeeds by coincidence gets trusted on the next one.
  When reporting an overlap between two PRs, say what the other PR claims, not only where it sits.

## PR-watcher requirements

`session-worker` states the requirement — a process that polls check state and mergeability, sleeps between polls, wakes on a transition, and reads only provider-controlled state.
Two additions come from what broke here:

- **Handle docs-only PRs that trigger zero CI checks.** Treat zero-checks plus mergeable as ready, and keep a periodic backstop poll, since an event-only watcher misses them entirely.
- **Re-emit on transitions**, not once-and-forever: PRs flip-flop as siblings merge.

**Do not arm a watch during a known-dirty window.** [`pr-mergeability-watch.sh`](../../scripts/agent/pr-mergeability-watch.sh) polls before its first sleep, so a watch armed against a PR that is already `DIRTY` fires `conflict` and exits within one `gh` call, spending the watch on a state you already knew.
Arm it after the heal reports `CLEAN`.
The inverse is not a symptom: an instant fire *after* a clean read means the PR went dirty in between, which is the watch working.

**Leave the watch armed once the PR is enqueued, and do not push on its wakes.** The `dequeued` exit is how an eviction is noticed.
A `conflict` wake on a PR still in the queue asks for a push the queue rejects (`GH006`), and dequeuing to act on it would revoke a merge decision.
A fresh watch on that PR would fire `conflict` again at once, so read `isInMergeQueue` at the next reconcile instead, and arm one when the queue has removed the PR.

## The no-secrets rule

Workers must never read, print, log, or pass any secret to a model, and the campaign must not introduce stored credentials.
Where a task seems to need a secret (e.g. image signing), prefer the keyless/OIDC path; if that is genuinely infeasible, the worker **flags it** rather than introducing a key.
Some tasks simply cannot run autonomously under this rule (e.g. anything needing real production credentials) — exclude them explicitly and hand them to a human.

## Pre-flight checklist

Only the items this repo adds; the skills' own checks are theirs.

- [ ] Batch chosen, each item independent and one-PR-sized, with the theme taken from the dispatcher's opening question and checked against the release plan doc where one exists ([what each half means here](#what-the-release-theme-means-here)).
- [ ] No two items in one wave edit the same routed registry file (`scripts/README.md`, `mk/gate-lists.mk`, `docs/plan/README.md`, `docs/roadmap.md`; re-read `.gitattributes`) ([why](#the-dispatcher-owns-assignment-not-coordination-files)); streams grouped by shared **docs** as well as code.
- [ ] Concurrency cap taken from `scripts/agent/local-throttle.sh workers`, or a deliberate `GAG_DISPATCH_WORKERS` override.
- [ ] pr-sentinel installed in each worker session, launched bare, with `PR_SENTINEL_TIMEOUT` and `PR_SENTINEL_WATCH_UNTIL` left to `.claude/settings.json`.
- [ ] Post-`ready` window covered by `scripts/agent/pr-mergeability-watch.sh` per handed-off PR, armed after a clean read.
- [ ] Credential-gated and live-cluster items excluded up front.
- [ ] Cleanup plan for leftover worktrees/branches at the end.

## Anti-patterns paid for here

`session-orchestrator`'s own list carries the portable ones.
These four were paid for in this repo:

- **Relaunching pr-sentinel on `ready`.** It re-reports `ready` at once and the relaunch loop spins without sleeping.
  Measured, not assumed: the first draft of this doc shipped that rule and PR #892 span on it immediately.
- **Decorating the watcher launch with an env prefix.** It costs the launch its auto-allow, so every relaunch prompts and an unattended worker stops relaunching.
  This is what made a stale "branch-guard blocks force-push" note expensive: it forced a `PR_SENTINEL_HEAL=merge` prefix onto every launch, for a restriction branch-guard's default `strict` policy does not actually impose.
- **Burning a session in an active `gh pr checks --watch` loop.** It pins the main thread so you cannot iterate while CI runs, and pr-sentinel's `PreToolUse` hook denies it outright.
- **Filing a row for work a dispatched worker is already shipping.** A dispatcher filed Q766 while its own worker filed the same row and deleted it inside one PR, so landing both would have re-opened shipped work as an open item.
  A row that is filed and closed within a single PR is never an open row anywhere the dispatcher looks, and the store the dispatcher searches cannot show it.
  Before filing anything that names a dispatched item's subject, read that worker's PR diff for `docs/queue/` rather than searching the store.
