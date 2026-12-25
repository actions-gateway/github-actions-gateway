# Agent reference: Go workspaces, vendoring, and worktrees

## Workspace layout

This repo uses a `go.work` workspace with no root-level Go module.
The workspace modules are listed below in dependency order (leaf first).
The **Internal deps** column lists the other workspace modules each one imports via `replace` directives:

| Directory | Module path | Internal deps |
|---|---|---|
| `api/` | `github.com/actions-gateway/github-actions-gateway/api` | none |
| `githubapp/` | `github.com/actions-gateway/github-actions-gateway/githubapp` | none |
| `broker/` | `github.com/actions-gateway/github-actions-gateway/broker` | `githubapp` |
| `scaleset/` | `github.com/actions-gateway/github-actions-gateway/scaleset` | `githubapp` |
| `cmd/probe/` | `github.com/actions-gateway/github-actions-gateway/probe` | `broker`, `githubapp`, `scaleset` |
| `cmd/agc/` | `github.com/actions-gateway/github-actions-gateway/agc` | `api`, `broker`, `githubapp` |
| `cmd/gmc/` | `github.com/actions-gateway/github-actions-gateway/gmc` | `api`, `broker`, `githubapp`, `agc` |
| `cmd/proxy/` | `github.com/actions-gateway/github-actions-gateway/proxy` | none |
| `cmd/worker/` | `github.com/actions-gateway/github-actions-gateway/worker` | none |
| `cmd/oomreporter/` | `github.com/actions-gateway/github-actions-gateway/oomreporter` | none |
| `test/fakegithub/` | `github.com/actions-gateway/github-actions-gateway/fakegithub` | `broker` |

The `api/` module holds the v2 (`actions-gateway.com`) API kinds shared by both controllers.
It is a pure API leaf — only `k8s.io/*` and `controller-runtime` scheme deps, no internal deps — so both `agc` and `gmc` import it without inverting the layering.
It exists to break a would-be module cycle: the AGC's `RunnerSet` reconciler must read the GMC-group `ActionsGateway`/`EgressProxy`, but `gmc` already imports `agc`, so the shared kinds live in this neutral module instead of either controller importing the other's API package (Q164).

### Dependency direction

The internal-dep edges form a directed acyclic graph that fans out from the two shared libraries (each arrow reads "depends on"):

```
probe ─┐
agc ───┼─► broker ─► githubapp
gmc ───┘
fakegithub ─► broker   (broker/brokerstub only — the stdlib-only shared-double core)
gmc ─► agc
agc, gmc ─► api
scaleset ─► githubapp

proxy, worker, oomreporter   (standalone — no internal deps)
```

`scaleset` (the GAG-owned runner-scale-set protocol client, Q264 Option E) is a `broker`-style leaf that depends only on `githubapp`; it has no importer yet — the AGC will import it in Q264 P3 when the scale-set acquisition tier lands.

`githubapp` (GitHub App auth/JWT) and `broker` (the GitHub broker client) are the shared libraries; the `cmd/*` binaries depend *on* them, never the reverse.
`api` (the shared v2 API kinds) is a third leaf both controllers depend on.
The one cross-binary edge is `gmc → agc` (the Gateway Manager Controller imports the Actions Gateway Controller's API types to provision instances); the `api` leaf exists precisely so the AGC can read the GMC-group v2 kinds without an `agc → gmc` back-edge that would close a cycle.
**Keep edges pointing toward the leaves:** a new import that makes `githubapp`, `broker`, or `api` depend on a `cmd/*` module, or makes `agc` depend on `gmc`, inverts the layering and should be restructured instead.
Go's compiler rejects outright *cycles* for free; this graph captures the intended *direction* so a technically-legal-but-wrong edge is caught in review.
`scripts/go/go-work-tidy.sh` does not follow this order: it tidies the members in `go.work` order.

All runtime modules share a single `vendor/` at the repo root, produced by `go work vendor` and committed to git.
Docker builds and CI rely on this — they invoke `go build` with `-mod=vendor` auto-selected (no proxy.golang.org during build).

`test/fakegithub` is an HTTP stub used by fake-GitHub e2e tests, listed in `go.work` so its packages are covered by `go work vendor`.
It imports one internal package — `broker/brokerstub`, the shared session/credential mechanics every in-repo broker double now builds on (Q368) — which is deliberately standard-library-only, so the fakegithub binary links no third-party code and its distroless, Trivy-scanned image stays lean.
Keep `broker/brokerstub` dependency-free for that reason: an import of the `broker` client (githubapp/JWT/Prometheus) would enlarge the scanned surface.

`tools/` has its own separate `vendor/` (`tools/vendor/`) for the kubebuilder/controller-gen toolchain.
That's independent and managed by `make tools`.
Do not merge it into the workspace vendor.
It holds pinned third-party tools only — first-party Go tooling gets its own module, per [First-party Go tooling stays outside the workspace](#first-party-go-tooling-stays-outside-the-workspace).

When you need to *read* a dependency's source, read the committed `vendor/` (or `tools/vendor/`) tree, not the module cache — `~/go/pkg/mod` sits outside the worktree (so workspace-guard prompts on it) *and* may hold a different version than the `-mod=vendor` build actually uses.
Some vendored modules ship their own `CLAUDE.md` or `AGENTS.md` (gosec's, for one), which Claude Code would otherwise load as instructions once a session reads a file beside it.
`claudeMdExcludes` in `.claude/settings.json` keeps both out of the context, because `go mod vendor` cannot leave the files behind and Dependabot regenerates `vendor/` on every bump.

### Why replace directives are still present

`broker`, `githubapp`, and the `cmd/*` modules depend on each other using `replace` directives in their individual `go.mod` files, even though the workspace `use` directives already provide local overrides at build time.
This is necessary because `go mod tidy` and `go work sync` validate that required versions are resolvable; the zero pseudo-version placeholder (`v0.0.0-00010101000000-000000000000`) is only valid alongside a `replace` directive.
Do not remove those `replace` lines — they are load-bearing for tidy.

## First-party Go tooling stays outside the workspace

Repo tooling written in Go — gate implementations, linters, report generators — goes in `devtools/`, a module deliberately **not** listed in `go.work`.

| Directory | Holds | In `go.work`? |
|---|---|---|
| `tools/` | pinned **third-party** build tools (`tools.go` blank imports, built by `make tools` into `.build/`) | no |
| `devtools/` | **first-party** Go programs backing `make` targets | no |

Packages inside `devtools/` are grouped by the gate that runs them, mirroring `scripts/`: `devtools/ci/pathfilters/` is the Go half of a `ci/` gate whose entry point stays [`scripts/ci/check-path-filters.sh`](../../scripts/ci/check-path-filters.sh).
That keeps "which gate runs this?" answerable from the path, which is what the CI path filters need — they are plain prefix globs.

A gate needs no separate compile step in its Makefile target: `go build`/`go run` cache, so the first invocation pays the compile and later ones do not.
Which of the two to use depends on how often the gate calls the program:

- **Called once** — `go run` from the module directory, like `tools/`: `(cd devtools && go run ./ci/pathfilters …)`.
  Warm that costs ~42ms.
- **Called in a loop** — build once into the gitignored `.build/` and exec the binary, which costs ~17ms a call against ~42ms for a `go run` that re-links every time.
  `check-path-filters.sh` does this in `ensure_pathfilters`; it invokes the extractor dozens of times per run.
- **Its exit status is the gate's verdict** — build and exec even when called once.
  `go run` adds an `exit status 1` line of its own to stderr on top of the program's findings, and suppressing that would suppress the toolchain's compile errors with it.
  `check-doc-links.sh` builds for this reason.
  Put the binary beside the source it is built from, not under the tree being checked: a test suite points the gate at a throwaway repo.

Every gate here already passes `-o` into the gitignored `.build/`.
Building one **by hand** while iterating is the case that does not: `go build ./<group>/<tool>` with no `-o` drops the binary in the module directory under the package's own name, where nothing ignores it and only reading `git status` before staging catches it.
Point `GOBIN` at the same ignored directory instead, and an ad-hoc build lands where the gates' binaries already do:

```bash
(cd devtools && GOWORK=off GOBIN="$(git rev-parse --show-toplevel)/.build" go install ./release/semverfloor)
```

That scales with the tree: `devtools/` holds ten `main` packages, so the alternative is ten `.gitignore` entries to keep in step with it.

### Why it stays out of the workspace, and out of `scripts/`

[`scripts/ci/check-path-filters.sh`](../../scripts/ci/check-path-filters.sh) fails any workspace-covering filter that does not match every `go.work` module, and that set includes `e2e-test.yml:e2e` and `security-scan.yml:code`.
A module in the workspace therefore drags every change to it through an image bake and an e2e cluster — an unbounded per-PR cost to pay for a docs linter.

It cannot live under `scripts/` either.
A Go module brings a `vendor/` tree, and vendored dependencies ship shell scripts (45 across the current `vendor/` and `tools/vendor/` — `zap/checklicense.sh`, `kubebuilder/test_e2e.sh`, and others).
[`make script-modes-check`](../../scripts/ci/check-script-modes.sh) reads every `scripts/**/*.sh` recursively, so third-party shell would land in a gate that asserts this repo's executable-bit conventions.
The shellcheck and errexit-prologue gates read every `*.sh` in the tree but exclude `vendor/` by pattern (Q1088), so they are not the obstacle.

### Wiring a new first-party module

Outside `go.work` the Go gates do not see the module: `go-test.sh`, `go-lint.sh`, `coverage.sh` and `go-vulncheck.sh` all iterate `workspace_modules()` (`go work edit -json`).
What they loop with `GOWORK=off` is `firstparty_nonworkspace_modules()` in [`scripts/lib/common.sh`](../../scripts/lib/common.sh), and **that needs no edit** — it is `nonworkspace_modules()` (every tracked `go.mod` outside `go.work`, vendored trees excluded) minus `tools/`.
`go-work-tidy.sh` consumes the wider `nonworkspace_modules()`, because `go mod tidy` normalises a module's files whoever wrote its imports.
Both were hand-maintained lists until Q670/Q667, where the cost of a gate that covers a module only on remembering to widen it was measured directly: forgetting is silent, and every gate stays green.
What still needs doing:

1. Vendor it in [`scripts/go/vendor-sync.sh`](../../scripts/go/vendor-sync.sh), beside the existing `tools/` line: `(cd devtools && GOWORK=off go mod vendor)`, and add the same tree to [`scripts/go/vendor-check.sh`](../../scripts/go/vendor-check.sh) so the integrity gate actually diffs it.
2. Add `<module>/vendor/**` to the `vendor` path filter, so that gate re-runs when the tree changes.
3. Classify `<module>/**` in a **narrow** CI path filter — the lint/scripts jobs, never e2e — so `check-path-filters.sh` assertion 1 passes.
4. Add a pointer from [`scripts/README.md`](../../scripts/README.md) so the gate map stays in one place.

**It owes no `THIRD-PARTY-NOTICES` entry.** That file is generated from the repo-root `vendor/` tree alone, because attribution is triggered by distributing a binary and these modules are never shipped — the same reason `tools/vendor/` is excluded.
Adding a dependency here is therefore not a notices change.
Scope rule and the source-tree/SBOM distinctions: [building.md](building.md#what-it-covers--and-why-build-time-tooling-does-not).

Each gate needs its own `GOWORK=off` pass rather than a widened module list: they run a single workspace-wide invocation (`go test` over every module pattern, `gofmt -l` over every module dir), and that invocation resolves against `go.work`, which by construction does not list this module.

`coverage.sh` is no exception: it gives each non-workspace module a `GOWORK=off` run and a profile of its own, then measures and ratchets it against a baseline row like a workspace module ([testing.md](testing.md#coverage-measurement-and-the-ratchet)).

`scripts/go/check-go-version.sh` needs no change: it already asserts a single `go` directive across every `go.mod`, so a new module inherits the check.

## Changing dependencies

When you change any module's `go.mod` (add, upgrade, or remove a dep):

1. Run `scripts/go/go-work-tidy.sh` to tidy every module.
2. Run `go work sync` to sync the workspace build list.
   It can raise a requirement in a module step 1 already tidied, leaving that module's `go.sum` short, so repeat steps 1 and 2 until step 2 changes nothing.
3. Run `go work vendor` at the repo root to update the shared `vendor/`.
4. Regenerate everything derived from a dependency: `make generate`, then `make chart-crds`, then `make api-reference`.
5. Commit the `go.mod`, `go.sum`, `vendor/`, and regenerated files together in the same commit so they stay in sync.

`make deps-sync` runs all of the above in one shot, so you can do the whole sync with a single command and then commit the result.
It is the same remedy the [Dependabot auto-sync workflow](#dependabot-go-bumps-are-auto-synced) runs.
`make vendor-sync` (→ [`scripts/go/vendor-sync.sh`](../../scripts/go/vendor-sync.sh)) is its vendoring half alone (steps 1–3 plus the `THIRD-PARTY-NOTICES` regen), and is what `vendor-check` and `tidy-check` name as their remedy.

**Step 4 is not optional for a `k8s.io/*` bump.** The CRDs embed upstream core types, so a Kubernetes minor bump lands new fields and reworded descriptions in controller-gen's output, which flows on into the chart CRD templates and moves the schema version `docs/reference/api.md` links against.
Skipping it leaves `codegen-check`, `chart-crds-check`, and `api-reference-check` red on a tree whose `vendor-check` and `tidy-check` are green.

If the change **added, removed, or re-pointed an inter-module `replace` edge** (or added/deleted a workspace module), also update the module table's **Internal deps** column and the **Dependency direction** graph in [Workspace layout](#workspace-layout) above — those are maintained by hand and will otherwise drift.

Do not run `go mod tidy` or `go mod vendor` inside an individual module — that produces state that conflicts with the workspace vendor.
`scripts/go/go-work-tidy.sh` tidies every module from the repo root instead.

### Module-file tidiness is gated in CI

`go mod tidy` is the canonical normaliser for each module's `go.mod`/`go.sum`: it adds the missing entries (including a `/go.mod` hash row for every module in the build graph) and drops the unused ones.
If a committed `go.sum` is not in that canonical shape, step 1 above re-adds those rows and step 2 re-resolves any stale indirect `require` versions — producing a spurious diff that contributors keep reverting (Q94).
The `tidy-check` CI job (`make tidy-check` → `scripts/go/go-tidy-check.sh`) re-runs steps 1–2 and fails on any drift in `go.mod`/`go.sum`/`go.work.sum`, so the committed module files stay tidy-canonical.
Run `make tidy-check` locally to reproduce the gate; like `vendor-check` it can need network on a cold cache, so it is intentionally **not** part of the fast `make check` gate.
The remedy for a failure is steps 1–2 + commit, never an exemption.
The exception is a module download the proxy cut off (`stream error:` on a module zip): `tidy-check` and `vendor-check` retry that up to three times, and a failure that outlasts the retries says it is a network failure, so re-run the job instead (Q1314).

**The gate's reach is step 1's module list, not its diff.** It diffs `**/go.mod` across the whole repo, so `devtools/` and `tools/` were always inside the pathspec — but step 1 enumerated `go.work` alone, so nothing rewrote them and a tidy defect committed in both passed the gate clean (Q667).
`go-work-tidy.sh` now tidies the non-workspace modules too, discovered rather than named; [`go-work-tidy-test.sh`](../../scripts/go/go-work-tidy-test.sh) asserts every tracked module gets a `go mod tidy`, so the next module is covered without widening a list.
Reproducing this class of defect needs the injected untidiness **committed**: an uncommitted `go.mod` edit is itself drift the gate reports, which fails it for the wrong reason and reads as coverage.

**Editing imports is a dependency change.** Adding the first import of a module `go.mod` records as `// indirect` promotes it to a direct `require`; dropping the last import demotes or removes it.
Either way the module files are untidy with nothing but a `.go` file in the diff, so run steps 1–2 after an import edit, not just after a version bump.
The `tidy-check` job's path filter watches `**/*.go` for exactly this reason (Q545): before it did, PR #890 merged an untidy `cmd/gmc/go.mod` and the gate then failed on `main` — and on every branch cut from it — until #907 re-tidied six days later.

### Vendor integrity is gated in CI

`go build -mod=vendor` checks only `vendor/modules.txt` consistency — it never verifies that the vendored *source* matches the hashes in `go.sum`, so a tampered `vendor/` (or `tools/vendor/`) edit would compile into the signed release images undetected (Q126).
The `vendor-check` CI job (`make vendor-check` → `scripts/go/vendor-check.sh`) re-runs the vendor flow above — which re-fetches every module verified against `go.sum` — and fails on any diff against the committed trees.
Run `make vendor-check` locally to reproduce the gate; it needs network on a cold module cache (it re-fetches from the proxy), so it is intentionally **not** part of the fast `make check` gate.

A **Dependabot** `go.mod`/`go.sum` bump lands a desynced vendor tree (the bot can't run `go work vendor`), so it fails this gate by design — the fix is the follow-up vendor sync, which is now automated (see [Dependabot Go bumps are auto-synced](#dependabot-go-bumps-are-auto-synced) below), not an exemption.

### Dependabot Go bumps are auto-synced

A Dependabot Go-module PR updates one module's `go.mod`/`go.sum` but **cannot** run `go work vendor`, `go work sync`, or regenerate `THIRD-PARTY-NOTICES`.
So the shared `vendor/`, `tools/vendor/`, `devtools/vendor/`, `go.work.sum`, and `THIRD-PARTY-NOTICES` all desync and the `vendor-check`, `tidy-check`, and `license-notices` gates fail together — historically (#198) a maintainer had to hand-craft a sync commit.

The `dependabot-go-sync` workflow (`.github/workflows/dependabot-go-sync.yml`, Q111) does that for you.
It triggers on every PR but its job runs only for a same-repo, Dependabot-authored PR whose branch is a Go-module update (`dependabot/go_modules/…` — the branch slug is `go_modules`, not the `gomod` package-ecosystem key in `dependabot.yml`).
It runs [`dependabot-deps-sync.sh`](../../scripts/ci/dependabot-deps-sync.sh), which is `make deps-sync` for a workspace or `devtools/` bump and `make vendor-sync` for one that changes `tools/`, and pushes any resulting diff back onto the Dependabot branch as a `chore(deps): sync …` commit.
It no-ops cleanly (no commit) when nothing drifted, so a metadata-only bump costs one fast run.

Run the same remedy locally with `make deps-sync` whenever you change a dependency by hand.

**A `tools/` PR is only re-vendored, so its generated output is yours to update.** The full sync builds and runs controller-gen from `tools/vendor`, and this job holds a token that can push.
When the new controller-gen or crd-ref-docs changes its output, `codegen-check`, `chart-crds-check` or `api-reference-check` goes red on the PR.
Read the bump, then check out the branch, run `make deps-sync` and push the result.

#### Why `tools/go.mod` carries a placeholder `replace`

`tools/go.mod` replaces a module that does not exist with a path that does not exist, and nothing imports either.
Dependabot cannot update the module without it.

Dependabot runs `go mod vendor` in any module that has a `vendor/modules.txt`.
In `tools/`, Go finds the repo's `go.work` and refuses: `'go mod vendor' cannot be run in workspace mode`.
Every update then fails, security updates included, and Dependabot had never landed one here before the placeholder.
Upstream declined to set `GOWORK=off` ([dependabot-core#14268](https://github.com/dependabot/dependabot-core/pull/14268)).

A `replace` to a missing path makes Dependabot skip `go mod tidy` and `go mod vendor` and change only `go.mod` and `go.sum` (read in dependabot-core's `go_mod_updater.rb` and `replace_stubber.rb`, 2026-12-22).
The sync job runs both commands afterwards.
`devtools/go.mod` carries the same placeholder, for the same reason.
[`dependabot-deps-sync-test.sh`](../../scripts/ci/dependabot-deps-sync-test.sh) fails if the placeholder goes missing.

### A synced branch stops auto-rebasing, and is rebased for you

Dependabot only rebases a branch it still owns, and the `chore(deps): sync …` commit marks the branch as modified by someone else.
From that point Dependabot leaves it alone, so a synced PR that is not merged before `main` moves under it strands and never self-heals.

It strands two ways, and both want the same remedy.
It goes **permanently conflicting** when `main` edits the same `go.mod` rows.
Or it stays cleanly mergeable and goes **permanently red**, because a required gate reads state that moves on its own: `release-pins-check` compares the install and upgrade pins against the newest stable tag, so tagging a release reddens every branch based before it, whatever that branch contains.
Measured 2026-09-16 on [#1878](https://github.com/actions-gateway/github-actions-gateway/pull/1878) and [#1880](https://github.com/actions-gateway/github-actions-gateway/pull/1880): both `MERGEABLE`, both failing `release-pins` and `doc-links-gate`, neither touching a single file under `docs/`, and `main` green on the same gates.
That verdict is a function of wall-clock time rather than of the branch, so only a rebase clears it (Q1118).

The `dependabot-rebase-stale` workflow (`.github/workflows/dependabot-rebase-stale.yml`, Q427) rescues both.
On every `main` push, plus a daily safety net at 07:47 UTC and `workflow_dispatch`, it looks for open, same-repo Dependabot `go_modules` PRs whose branch tip is no longer Dependabot's, and rebases each stranded one with [`scripts/ci/dependabot-rebase-stale.sh`](../../scripts/ci/dependabot-rebase-stale.sh).
A PR counts as stranded when it is `CONFLICTING`, or when it is behind `main` **and** its checks are failing.
Both halves of that second test carry weight: a behind-but-green PR is left to the merge queue, which rebases it there, and a PR level with `main` that is red is red on its own tree, so replaying it would reproduce the same red.
Requiring the checks to be *failing* is also what stops the workflow rescuing a head it pushed itself.
GitHub withholds the runs a `GITHUB_TOKEN` push creates, and a withheld head carries check suites at `action_required` with no check runs under them, so its `statusCheckRollup` is empty and the rescue arm reads no failing checks and declines.
That is the same empty check list the section below describes, and it is why the bound on a repeated rescue is the maintainer's **approval**, not the next `main` push: until someone releases the runs there is nothing for this arm to read as red (Q1052, Q1118).
**What that costs, on a bump whose failure is real rather than stale.** The arm cannot tell a gate reading state that moves on its own from a bump that genuinely breaks the build, because both read as behind-and-red, so it replays both.
Replaying a genuinely broken one trades a clear red required gate for a head carrying no checks at all, which is the state Q1052 measures as indistinguishable from a pull request nobody has pushed to and able to age unnoticed.
It becomes legible again only when someone clicks **Approve and run**, which is the same click the rescue already needs.
The branch-tip check matters: a branch the bot still owns rebases itself, and force-pushing over that would clobber it mid-flight.
A run is capped at `MAX_PRS=3` PRs and names any it defers to the next run.

**It replays, it never merges.** The conflicted tree is discarded outright: the branch is reset to current `main`, every version bump the PR introduced is re-applied there with `go get`, and `dependabot-deps-sync.sh` regenerates the vendor trees, `go.work.sum`, `THIRD-PARTY-NOTICES`, and, unless the PR changes `tools/`, the controller-gen output derived from them.
Bumps are recovered by diffing the `require` directives of each `go.mod` between the merge base and the branch tip, so a *grouped* PR ("bump the go-deps group across 1 directory with 5 updates") replays every one of its modules.
The branch name carries only the group's hash, so it cannot be parsed for this.

Replaying rather than merging is what makes it safe.
The branch's `go.mod`/`go.sum` were resolved against the older `main`, so a merge can silently *downgrade* a module `main` has since moved forward: PRs #733, #734, and #735 each conflicted only in `api/go.mod` and `api/go.sum`, yet merging any of them as-is would have reverted `golang.org/x/text` from v0.39.0 back to v0.38.0 across `api/`, `cmd/agc`, and `cmd/gmc`.
Each bump is additionally guarded by Go's own signal: a `go get` that prints `downgraded` is rolled back and skipped, which also catches the transitive downgrades a direct version comparison would miss.
A PR whose every bump is already on `main` is pushed nothing at all and left for a human to close.

So **never hand-resolve that conflict**, and never reach for a merge commit.
Merge Go bump PRs promptly; if one goes stale, the workflow rebases it.

**Why the workflow rebases instead of commenting `@dependabot recreate`.** Because it cannot.
Dependabot accepts comment commands only from **users** with push access, and rejects GitHub Apps and bots outright with "Sorry, only users with push access can use that command" ([dependabot/dependabot-core#9147](https://github.com/dependabot/dependabot-core/issues/9147), still open).
A comment posted by `github-actions[bot]` with the workflow's `GITHUB_TOKEN` is ignored.
This repo deliberately stores no Personal Access Token, so the automation has to do the rebase itself.
A maintainer typing `@dependabot recreate` by hand still works, and remains the equivalent manual remedy.

Run it locally against the live repo with `scripts/ci/dependabot-rebase-stale.sh --list` (print what it would act on), `--dry-run` (rebase locally, push nothing), `--bumps A/go.mod B/go.mod` (print the bumps it would extract from a pair of files), or `--verdict STATE BEHIND CHECKS` (print the stranded-or-not decision for three readings, without touching GitHub).

### Both bot pushes leave the checks withheld pending approval

The sync commit and the rebase force-push are both pushed with the workflow's default `GITHUB_TOKEN`.
GitHub **does** create the workflow runs for that push, and then holds them: every run on the new head is created with conclusion `action_required` and does not start until someone approves it.
So an empty check list on a synced PR is a hold rather than a workflow that never fired, and it never clears on its own (Q1052, which owns the measurement and the detection gap).

**Release them with "Approve and run"** on the PR's checks tab.
That starts the runs already sitting on the current head, in place, as attempt 2.
It is also the path every released case in this repo has actually taken: of the ten historical cases Q1052 measured, nine have zero `reopened` timeline events and `run_attempt: 2` on the same run id.
Closing and reopening the PR fires a fresh `pull_request` event, which queues a second full set of runs at attempt 1 rather than starting the ones already on the head.
On [#1695](https://github.com/actions-gateway/github-actions-gateway/pull/1695), the only pull request here carrying both sets on one head, that second set was not withheld: all 13 of its runs have `created_at` equal to `run_started_at`.
So prefer "Approve and run" because it releases what is already queued instead of re-running the whole matrix, not because reopening fails.

**The loop safety does not come from the trigger being suppressed, because it is not suppressed.** Approving the withheld runs re-runs `dependabot-go-sync` against its own sync commit: its `if:` gates on the pull request's author, which is still `dependabot[bot]` after a `github-actions[bot]` force-push, so that guard does not stop the re-fire either.
What bounds the chain is the approval gate itself, one per generation, so it cannot run away unattended.
A pass over an already-synced tree commits nothing and the chain stops there; a pass that finds fresh drift, because `main` moved under the branch, commits again and the next generation is withheld in its turn.
`make deps-sync` repeats the tidy and `go work sync` pair until `go work sync` changes nothing, so the first bot commit leaves no shortfall for a second pass to commit.
Measured 2026-09-04 on [#1821](https://github.com/actions-gateway/github-actions-gateway/pull/1821): the approved sync run `33508119165` ran from 21:15:28Z to 21:16:23Z and pushed a second `chore(deps): sync workspace vendor + THIRD-PARTY-NOTICES` commit, `df7e39c`, authored 21:16:17Z, whose own 16 runs all read `action_required` at attempt 1.
That commit added 34 `/go.mod` hashes and nothing else: the shortfall a single tidy-and-sync pass left, not `main` moving.

Using a stored Personal Access Token (PAT) instead of `GITHUB_TOKEN` would let the checks run without the hold, but the repo deliberately keeps no such credential, so the approval click is the accepted trade-off.
(Fork-authored Dependabot PRs are out of scope: `GITHUB_TOKEN` can't push to a fork, and this repo's Dependabot pushes branches to the repo itself, not a fork.)

## Worktrees

Worktrees (`.claude/worktrees/<name>/`) each have their own `go.work` that may differ from the root one.

**Running go commands in a worktree:** `go test ./...` from the worktree root fails because `.` is not in `go.work`'s `use` block.
Use per-module commands instead — Go finds `go.work` by walking up parent directories from `cmd/agc`, `cmd/probe`, etc. To run a single go command against a specific module from the worktree root, set `GOWORK` explicitly:

```bash
GOWORK=/path/to/worktree/go.work go build github.com/actions-gateway/github-actions-gateway/agc/...
```

**No root module at the repo root.** There is no `./go.mod` and no `use .` in `go.work`.
An earlier revision had a root module (`github.com/actions-gateway/github-actions-gateway`) that had to be supplied via `replace` rather than `use` to work around a Go workspace prefix-match bug (Go resolved packages under `.../agc/...` to the root module instead of `cmd/agc/` when both appeared in `use`).
The root module was dropped entirely in the broker/githubapp refactor (commit `6c23b0d`), eliminating the ambiguity.
Do not add `use .` or a `replace github.com/actions-gateway/github-actions-gateway => ./` back — it would reintroduce the prefix-match problem.
