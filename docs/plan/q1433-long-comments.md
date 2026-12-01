# Q1433: the long-comment half

[Q1433](../queue/Q1433.md) has two halves.
The mechanical one, dropping finished backlog IDs and other provenance from comments, ran as a series of per-area sweeps from 2026-11-28.
This plan scopes the other one: comment blocks longer than [code-comments.md](../development/code-comments.md#length) allows, whose content has to land somewhere before the comment shrinks, plus the two gating questions the row leaves open.

It measures the standing tree, cuts the work into pull requests (PRs) one worker can finish, and puts two decisions to the maintainer with the numbers beside them.
Nothing in source changes in the PR that adds this page.

## Status

| Phase | Scope | Status |
|---|---|---|
| Scoping | This page: population, starting set, content sample, slices, decisions | ✅ Measured 2026-11-29 at `06e3e18da` |
| A1 | The starting set: script headers over 70 lines under `scripts/` | ✅ Nine non-agent headers merged 2026-11-30 at `f54191f0c` ([result](#what-a1-landed)); the three `scripts/agent/` ones went to A1-agent, ✅ merged 2026-12-01 at `2d460c801` with the vendored pair [kept long](#what-phase-a-landed) |
| A2 | Area sweeps: shrink every long block to its contract and a pointer, log the rationale that has no other copy | ✅ All fifteen slices merged 2026-12-01, the last at `baec6a373` ([result](#what-phase-a-landed)) |
| B | Move the logged rationale into its receiving pages, then shrink those blocks | ❌ Open, unblocked by A2 |
| C | The two gate decisions, built or declined | ❌ Open, waits on A1 for the header decision |
| Z | Re-measure, correct `code-comments.md`'s figures, close the row | ❌ Open |

## The instrument

Every figure on this page comes from one script, [reproduced below](#reproducing-the-figures), run at the repo root of a checkout at `06e3e18da` (`origin/main` on 2026-11-29).
It imports `scripts/ci/check-comment-provenance.py` and uses that gate's per-language lexers, so a `#` inside a shell string or a `//` inside a Go string is never counted, and a workflow `run:` block is read as shell.

**A block** is a run of consecutive lines that each hold a whole-line comment.
A trailing comment after code is not part of any block, a shebang is not a comment, and a Python docstring is a block of its own.
Lines that are directives rather than prose are not counted: `+kubebuilder` and other `+` markers, `//go:`, `//nolint`, `# shellcheck`.
Blank comment lines inside a block are counted, so a block's length is what a reader scrolls past.

**A block's kind** is decided by position, which is all the syntax offers outside Go:

| Kind | How it is decided | Limit |
|---|---|---|
| Header | Nothing but comments, blank lines and a shebang above it. Python: the module docstring | 10 lines |
| Doc | Go: the next line is a top-level declaration, or the block is indented outside any function (a field or spec). Shell: the next line defines a function. Make: the next line is a target. Python: a class or function docstring | The contract; no number |
| In-body | Go: inside a top-level `func` body, found by gofmt's layout (`func` at column 0, closing `}` alone at column 0). Python: an indented `#` comment | 2 lines |
| Statement, ambiguous | Shell, YAML, Make and top-level Python: any other block, which sits above a statement | 2 lines if it is an implementation comment; nothing says whether it is |
| Exempt | Go comments indented inside `api/`, `cmd/agc/api/`, `cmd/gmc/api/` (CRD field godoc), and `charts/**/values.yaml` | None |

**Where kind cannot be decided.** The row found that a shell or YAML block above a statement can be documenting the case below it or narrating it, and the two look the same.
That holds on the standing tree: 3,392 shell blocks and 1,028 YAML blocks are in that kind, and indentation does not separate them (2,845 of the shell ones sit at column 0, in top-level script flow, not in a function).
Two further limits of the position rule: a Go package comment counts as a doc comment, though for a `main` package it is the file header in all but name (85 package comments, 56 of them over ten lines); and a shell file with two comment blocks before its first command has two headers (369 header blocks across 353 shell files).

## The population

Measured 2026-11-29 at `06e3e18da`: 18,100 whole-line comment blocks in 1,314 files.

| Language | Kind | Blocks | Over the kind's limit | 10 lines or more |
|---|---|---|---|---|
| Go | Doc | 4,185 | n/a | 441 |
| Go | In-body | 1,012 | 515 | 15 |
| Go | Floating (column 0, no declaration follows) | 76 | n/a | 25 |
| Go | Exempt (CRD fields) | 279 | n/a | 49 |
| Go tests | Doc | 3,441 | n/a | 148 |
| Go tests | In-body | 1,944 | 327 | 8 |
| Go tests | Floating | 113 | n/a | 25 |
| Shell | Header | 369 | 300 | 322 |
| Shell | Doc | 1,158 | n/a | 95 |
| Shell | Statement, ambiguous | 3,392 | 1,349 | 86 |
| Python | Header | 34 | 32 | 33 |
| Python | Doc | 297 | n/a | 34 |
| Python | In-body | 300 | 120 | 10 |
| Python | Statement, ambiguous | 173 | 90 | 14 |
| YAML | Header | 97 | 58 | 62 |
| YAML | Statement, ambiguous | 1,028 | 675 | 110 |
| YAML | Exempt (`values.yaml`) | 55 | n/a | 15 |
| Make | Header | 7 | 2 | 2 |
| Make | Doc | 104 | n/a | 12 |
| Make | Statement, ambiguous | 36 | 26 | 5 |

Over a numeric limit: **3,494 blocks** holding 26,873 lines, 16,749 of them past the limit.
Of those, 2,140 are the ambiguous kind, so a decidable count is **1,354**: 842 Go in-body blocks, 300 shell headers, 120 Python in-body blocks, 58 YAML headers, 32 Python headers and 2 Make headers.
Counted per file rather than per block, 301 of 353 shell headers exceed ten lines, 32 of 34 Python ones, and 58 of 94 YAML ones.

Go doc comments have no number to exceed.
Of 4,185, 441 run to ten lines or more and 138 to eighteen or more; the longest is 140 lines, the package comment of `test/fakegithub/main.go`.

As a cross-check on the instrument, Go non-test blocks of ten lines or more come to 530 here against the 550 that [code-comments.md](../development/code-comments.md#where-this-repos-comments-stand) measured on 2026-11-27 at `036f6ccc9`.
The difference is unreconciled: this count leaves out directive lines, and that page does not say how it delimited a block.

**Where the long blocks are.** This plan scopes the burn-down to blocks of ten lines or more outside the exempt kinds, 1,447 blocks holding 28,574 lines, and the slices below are cut from this table.
Shorter over-limit blocks (three to nine lines, 2,854 of them) stay under the page's existing rule, trimmed when a change touches the code they describe: the move-before-shrink problem the row names is a property of the long ones.

| Area | Blocks of 10+ lines | Lines | Files |
|---|---|---|---|
| `cmd/agc/internal/provisioner/` | 113 | 1,934 | 39 |
| `cmd/agc/internal/controller/` (not `integration/`) | 63 | 988 | 31 |
| `cmd/agc/internal/controller/integration/` | 30 | 427 | 17 |
| `cmd/agc/` rest | 68 | 1,025 | 30 |
| `cmd/gmc/test/` | 85 | 1,607 | 27 |
| `cmd/gmc/internal/controller/` (not `integration/`) | 67 | 1,074 | 27 |
| `cmd/gmc/internal/controller/integration/` | 18 | 235 | 11 |
| `cmd/gmc/` rest | 36 | 547 | 18 |
| `scripts/docs/` | 111 | 2,588 | 80 |
| `scripts/dogfood/` | 114 | 2,419 | 50 |
| `scripts/ci/` | 70 | 1,782 | 43 |
| `scripts/e2e/`, `scripts/manifest/` | 78 | 1,887 | 55 |
| `scripts/` rest, not `scripts/agent/` | 129 | 2,875 | 94 |
| `devtools/`, not `devtools/agent/` | 57 | 1,327 | 38 |
| `broker/`, `scaleset/`, `githubapp/`, `test/`, other `cmd/` | 99 | 1,943 | 43 |
| `scripts/agent/`, `devtools/agent/` | 52 | 1,256 | 23 |
| `.github/` | 90 | 1,388 | 29 |
| `charts/`, `cmd/*/config/`, `api/`, `cmd/*/api/`, `hooks/`, `mk/` | 54 | 1,187 | 34 |
| Everything else: `deploy/`, `updatecli.d/`, root `Makefile`, `mkdocs.yml` and other root YAML, `claude-usage/`, `docs/assets/`, `docs/operations/examples/` | 113 | 2,085 | 57 |

## The starting set

The row names script headers over 70 lines under `scripts/` as the place to start.
Measured 2026-11-29 at `06e3e18da`, twelve files, with each header's length in counted lines:

| File | Header lines | Rationale with no other copy | Already in `docs/` | History | Contract and usage | Procedure | Restates code | Where the docs copy is |
|---|---|---|---|---|---|---|---|---|
| `scripts/agent/local-throttle.sh` | 121 | 13 | 73 | 10 | 10 | 13 | 2 | `testing.md`, `parallel-dispatch.md` |
| `scripts/docs/check-plan-index.sh` | 118 | 47 | 34 | 34 | 3 | 0 | 0 | `maintaining-backlog.md`, `testing.md` |
| `scripts/dogfood/validate-release.sh` | 116 | 25 | 28 | 4 | 10 | 49 | 0 | `operations/release.md`, `testing.md`, `kind-iteration.md` |
| `scripts/ci/gate-list.sh` | 104 | 0 | 63 | 28 | 10 | 3 | 0 | `testing.md` |
| `scripts/ci/git-merge-gate-lists.sh` | 98 | 33 | 45 | 6 | 10 | 4 | 0 | `maintaining-backlog.md` |
| `scripts/e2e/mirror-timing.sh` | 96 | 55 | 16 | 4 | 10 | 10 | 1 | `operations/kata-dind-workloads.md` |
| `scripts/docs/git-merge-roadmap.sh` | 80 | 32 | 33 | 6 | 7 | 2 | 0 | `maintaining-backlog.md` |
| `scripts/agent/pr-mergeability-watch.py` | 78 | 50 | 10 | 9 | 9 | 0 | 0 | `parallel-dispatch.md` |
| `scripts/e2e/chart-released-upgrade-check.sh` | 75 | 4 | 45 | 6 | 10 | 10 | 0 | `testing.md`, `operations/upgrade.md`, `operations/release.md` |
| `scripts/agent/pr-requeue-eligible.py` | 73 | 24 | 43 | 0 | 6 | 0 | 0 | `parallel-dispatch.md` |
| `scripts/dogfood/e2e-mirror-hits.sh` | 74 | 21 | 27 | 6 | 10 | 10 | 0 | a plan, `q408-untrusted-pr-egress.md` |
| `scripts/dogfood/e2e-mirror-validate.sh` | 72 | 38 | 14 | 0 | 10 | 9 | 1 | a plan, `q408-untrusted-pr-egress.md` |
| **Total** | **1,105** | **342 (31%)** | **431 (39%)** | **113 (10%)** | **105 (10%)** | **110 (10%)** | **4** | |

The census's own header count for the two Python files is 79 and 74; the classification read the docstring body alone, 78 and 73.
Another 43 shell files under `scripts/` have headers of 41 to 70 lines, counted per file as the table above is; counted per block it is 42, because `scripts/dogfood/lib/lease.sh` has two header blocks.

## What the long blocks hold

**The sample.** 36 blocks drawn uniformly at random, `random.seed(1433)` then `random.sample`, from the 1,447 blocks of ten lines or more outside the exempt kinds; the draw is [listed below](#the-sample-draw).
Every line of each block was put in one of six classes:

- **Rationale with no other copy**: why the code or design is this way, rejected alternatives, measurements argued from, with `docs/` searched for the claim and nothing found.
- **Already in `docs/`**: the same rationale stated on a page, named in the tables' last column.
- **History**: what changed, what prompted it, dates; this belongs in a commit message.
- **Contract and usage**: what stays under `code-comments.md`, meaning a header's purpose and invocation, a doc comment's contract, a one-clause trap, precision the code cannot hold.
- **Procedure**: steps an operator or contributor follows, environment variables, how to debug; this belongs in `docs/operations/` or `docs/development/`.
- **Restates code.**

Readers who had not seen this plan's conclusions did the classification, three batches of twelve plus the starting set, each told to search `docs/` before calling a line unique.
Two of their calls were checked by reading both sides: `scripts/e2e/autoscaler-cluster.sh`'s 26 lines marked as already documented match the live-autoscaler section of `testing.md`, and `scripts/ci/gate-list.sh`'s twelve-rule list matches `testing.md`'s `gate-lists-check` section rule for rule.
The rest are unchecked judgments, and the readers flagged their already-documented calls as matches in substance, sometimes partial, and occasionally to a `docs/plan/archive/` page that is not a durable home.

**The result**, over 694 lines in the 36 blocks:

| Class | Lines | Share |
|---|---|---|
| Rationale with no other copy | 72 | 10% |
| Already in `docs/` | 224 | 32% |
| History | 40 | 6% |
| Contract and usage | 315 | 45% |
| Procedure | 17 | 2% |
| Restates code | 26 | 4% |

The unique rationale is concentrated: 9 of the 36 blocks hold any, and two script headers hold 46 of the 72 lines (`check-registry-mirror-render.sh` 26, `check-template-library.sh` 20).
A sample of 36 cannot pin the shares closely.
Resampling the 36 blocks with each block's lines kept together (20,000 draws, `random.seed(1433)`) gives 95% intervals of 3% to 18% for rationale with no other copy, 23% to 42% for already in `docs/`, 38% to 53% for contract, and 11% to 39% for the share of blocks holding any unique rationale.

**What it changes.** The row expected most long blocks to hold rationale with no other copy.
The sample says otherwise for long blocks in general, and the figure that carries it is the block count: 9 of 36 hold any, and the interval's upper end is under half.
By line, under half of a typical long block is contract that stays, a third is already in `docs/` and can go with a pointer, and the unique rationale that has to move first is about a tenth.
The starting set is the exception the row was pointing at: over 70 lines, a third of a header is unique rationale and the share of contract falls to a tenth.
So most of this half is deletion with a pointer, which needs no doc edit, and the doc edits concentrate in a few dozen blocks.

## Where moved rationale goes

The receiving pages named for every block that held unique rationale, across the sample and the starting set:

| Receiving page | Sources | Route |
|---|---|---|
| `docs/development/testing.md` | `local-throttle.sh`, `chart-released-upgrade-check.sh`, `check-template-library.sh`, `check-registry-mirror-render.sh`, `queue.py`, `cmd/worker/worker_test.go`, `.github/workflows/rung-order.yml`; `e2e-mirror-hits.sh` and `e2e-mirror-validate.sh` as the alternative to an operations page | Agent (B-test); `rung-order.yml` and `local-throttle.sh` route to the maintainer and go in B-maint and A1-agent |
| `docs/development/maintaining-backlog.md` | `check-plan-index.sh`, `git-merge-gate-lists.sh`, `git-merge-roadmap.sh` | Agent |
| `docs/development/parallel-dispatch.md` | `pr-mergeability-watch.py`, `pr-requeue-eligible.py` | Maintainer, in A1-agent, because both sources route there |
| `docs/development/bash-style.md` | `workflow-acting-steps-test.sh` | Agent |
| `docs/development/kubernetes-conventions.md` | `cmd/gmc/config/admission-policy/namespace-psa-guard.yaml` | Maintainer, in B-maint, because the source routes there |
| `docs/operations/release.md` | `validate-release.sh` | Maintainer |
| `docs/operations/kata-dind-workloads.md` | `mirror-timing.sh`, and `e2e-mirror-*.sh` if they go there | Maintainer |
| `docs/design/04-operational-flows.md` | `q422_quota_admission_test.go` (3 lines) | Maintainer |
| `docs/design/appendix-e-capacity-planning.md` | `cmd/gmc/internal/controller/agc_vpa.go` (3 lines) | Maintainer |

No sampled block needs a new page.
The registry-mirror gate's rationale has a second candidate outside `docs/`, `deploy/registry-mirror/README.md`, which the rendered site does not publish.
A slice that does need a page must add it to the `nav:` in `mkdocs.yml` in the same PR, or `make docs-build` fails under `--strict`; `mkdocs.yml` routes to the maintainer.

Two things follow for the cut.
`testing.md` is the dominant receiver, and at 4,297 lines (measured 2026-11-29) it is the page two parallel slices are most likely to edit at once.
And `docs/design/` received 6 of the 414 unique lines counted across the sample and starting set, so the maintainer's merges are driven by where the sources sit (`.github/`, `scripts/agent/`, `charts/`, the config trees), not by design pages.

## The slices

Route is read from [`.claude/merge-posture.md`](../../.claude/merge-posture.md) on 2026-11-29: `docs/design/**`, `docs/operations/**`, `.github/workflows/**`, `.github/actions/**`, `scripts/agent/**`, `devtools/agent/**`, `charts/**`, `cmd/*/config/**`, the `api/` CRD trees, `hooks/**`, `mk/gate-lists.mk`, `mkdocs.yml` and `docs/assets/**` route to the maintainer; `docs/development/`, `docs/plan/`, `docs/queue/` and the rest of the tree route to an agent.
The `session-review-mode` skill's `scripts/merge-posture.py --route` is the authority per PR (it is not in this repo, and `.claude/merge-posture.md` names it by the skill's path); this column is the prediction.

**The rule that makes Phase A parallel.** An A2 slice edits no doc page except its own ledger section on this one.
It cuts a long block to its contract, replaces the already-documented part with a pointer to the page that holds it, drops history and restated code, moves procedure only where a pointer already reaches it, and leaves the unique rationale in place, logging it under its slice's heading in [the ledger](#phase-b-ledger).
Phase B then moves each page's logged rationale in one PR per receiving page and shrinks those blocks.
The rationale is never deleted before its copy lands, and no two Phase A PRs share a doc page.
No slice edits [§ Status](#status) or this plan's row in `docs/plan/README.md`: the orchestrator flips both, once per phase, so fifteen parallel PRs do not collide on one table row.

**Scripts whose header is their `--help`.** A header is read by more than its next editor where the script prints it, and no reference search finds those readers.
Twelve shell scripts print some or all of their header: `scripts/ci/check-tools.sh`, `scripts/docs/alloc-queue-id.sh`, `scripts/docs/find-duplicate-rows.sh`, `scripts/dogfood/ci-identity-setup.sh`, `scripts/dogfood/soak-readings.sh`, `scripts/e2e/e2e-github-cleanup.sh`, and in `scripts/release/` `api-surface-since.sh`, `check-runner-window.sh`, `check-vuln-policy.sh`, `operator-caveats-since.sh`, `release-delta.sh` and `semver-floor.sh`.
Four Python scripts pass their whole module docstring to `argparse` as the help description: `scripts/docs/check-design-scope.py`, `check-row-commits.py`, `check-tier-claims.py` and `scripts/manifest/check-dashboard-render.py`.
Found with `git grep -n -E '(sed|awk|grep|head|tail).*("\$0"|\$0\b|BASH_SOURCE)' -- 'scripts/*.sh'` and `git grep -n __doc__ -- 'scripts/*.py'`, so a script that prints its header some other way is missed; treat the list as a floor.
`soak-readings.sh` printed a fixed range, `sed -n '2,28p'`, which a shortened header silently breaks; A2-7 moved its usage into a `usage()` heredoc.
A slice shrinking one of these headers keeps the usage it prints, or moves that usage into a `usage()` heredoc in the same PR, and compares `--help` output before and after.
Those sixteen fall in A2-6, A2-7, A2-8, A2-9 and A2-10.

The two patterns missed a third route, which A1 found: a merge driver hands its own path to `scripts/lib/merge-driver-common.sh` as `DRIVER_SELF`, and `--help` prints that file's header through the `awk` at line 131 of the library.
Four scripts do so, read 2026-11-30 at `f54191f0c` with `git grep -l merge-driver-common.sh -- scripts`: `scripts/ci/git-merge-gate-lists.sh` and `scripts/docs/git-merge-roadmap.sh`, both in A1's nine and already shrunk with their usage kept, and `scripts/docs/git-merge-plan-index.sh` and `scripts/docs/git-merge-script-index.sh`, which fall in A2-6.
A2-6 found a fourth route the patterns miss because it spans lines: `scripts/docs/reconcile-queue-rows.sh` runs `awk` over `"${BASH_SOURCE[0]}"` with the path on its own line.

**A1 runs first and alone**, because it is the worked example the A2 slices copy, and because the header decision waits on its rewritten headers.
It does its own moves, since nothing runs beside it.

| Slice | Paths | Receiving pages | Route | Runs |
|---|---|---|---|---|
| A1 | The nine non-agent starting-set headers | `testing.md`, `maintaining-backlog.md`; `kata-dind-workloads.md` rationale logged for B-pub, and none for `release.md` | Agent | First, alone, merged |
| A1-agent | `scripts/agent/local-throttle.sh`, `pr-mergeability-watch.py`, `pr-requeue-eligible.py`, and the rest of `scripts/agent/`, `devtools/agent/` | `parallel-dispatch.md`, `testing.md` | Maintainer | After A1, beside A2 if no A2 slice is moving into `testing.md` (none does) |
| A2-1 | `cmd/agc/internal/provisioner/` | Ledger only | Agent | Parallel |
| A2-2 | `cmd/agc/internal/controller/`, including `integration/` | Ledger only | Agent | Parallel |
| A2-3 | `cmd/agc/` rest | Ledger only | Agent | Parallel |
| A2-4 | `cmd/gmc/test/` | Ledger only | Agent | Parallel |
| A2-5 | `cmd/gmc/internal/controller/`, including `integration/`, and `cmd/gmc/` rest | Ledger only | Agent | Parallel |
| A2-6 | `scripts/docs/` | Ledger only | Agent | Parallel |
| A2-7 | `scripts/dogfood/` | Ledger only | Agent | Parallel |
| A2-8 | `scripts/ci/` | Ledger only | Agent | Parallel |
| A2-9 | `scripts/e2e/`, `scripts/manifest/` | Ledger only | Agent | Parallel |
| A2-10 | `scripts/` rest, not `scripts/agent/` | Ledger only | Agent | Parallel |
| A2-11 | `devtools/`, not `devtools/agent/` | Ledger only | Agent | Parallel |
| A2-12 | `broker/`, `scaleset/`, `githubapp/`, `test/`, other `cmd/` | Ledger only | Agent | Parallel |
| A2-13 | `deploy/`, `updatecli.d/`, root `Makefile` and root YAML other than `mkdocs.yml`, `claude-usage/` | Ledger only | Agent | Parallel |
| A2-wf | `.github/` | Ledger only | Maintainer | Parallel |
| A2-ship | `charts/`, `cmd/*/config/`, `api/`, `cmd/*/api/`, `hooks/`, `mk/`, `mkdocs.yml`, `docs/assets/`, `docs/operations/examples/` | Ledger only | Maintainer | Parallel |
| B-test | Agent-routed sources logged for `testing.md` | `testing.md` | Agent | After A2 |
| B-backlog | Agent-routed sources logged for `maintaining-backlog.md` | `maintaining-backlog.md` | Agent | After A2, beside B-test |
| B-dev | Agent-routed sources logged for every other `docs/development/` page | Those pages | Agent | After A2, beside B-test |
| B-pub | Sources logged for `docs/operations/` and `docs/design/` | Those pages | Maintainer | After A2, beside B-test |
| B-maint | Maintainer-routed sources logged for a `docs/development/` page | Those pages | Maintainer | After B-test, B-backlog and B-dev have merged |
| C-header | The header gate, if built | `code-comments.md` § What enforces this | Maintainer (`mk/gate-lists.mk`) | After A1 |
| C-go | The Go in-body cap, if built | `code-comments.md` § What enforces this | Maintainer (`mk/gate-lists.mk`) | Any time, but not beside C-header: both edit the same section |
| Z | Re-run the census, refresh `code-comments.md`'s table and figures, close the row | `code-comments.md` | Agent | Last |

**A1-agent cannot shrink two of its three starting-set headers here.** `scripts/agent/pr-mergeability-watch.py` and `scripts/agent/pr-requeue-eligible.py` are unmodified copies of files in the skills repo, held byte for byte by `make vendored-skills-check` ([skills.md](../development/skills.md#vendored-from-the-skills-repo)).
Their headers shrink upstream and arrive by re-vendor, or stay long and are named as kept; `local-throttle.sh` and the rest of the slice are unaffected.
The same holds for the rows above that send the pair's rationale to `parallel-dispatch.md`: copying it there is an edit this repo can make, and removing it from the header is not.
The starting-set figures for the pair are also stale, since a re-vendor on 2026-11-30 replaced both files: counted as the table counts them, their module docstrings span 103 and 73 lines at `f54191f0c`, against 78 and 73 when it was measured, so only `pr-mergeability-watch.py`'s grew.

The A2 slices are sized at roughly 1,000 to 2,900 lines of long blocks each, from [the area table](#the-population), which is the range the mechanical sweeps carried.
`scripts/` rest and `scripts/docs/` sit at the top of it; split either by subdirectory if a worker finds it does not fit one session.

**The maintainer's merges: at least five**, plus one per gate built in phase C. Three are forced by where the source sits, A1-agent, A2-wf and A2-ship, which no cut avoids short of leaving those comments long.
B-pub is the fourth, one PR for every `docs/operations/` and `docs/design/` receipt rather than one per page.
B-maint is the fifth: a source that routes to the maintainer and feeds a `docs/development/` page, which the sample already holds twice (`.github/workflows/rung-order.yml` into `testing.md`, `cmd/gmc/config/admission-policy/namespace-psa-guard.yaml` into `kubernetes-conventions.md`).
B-maint runs after the agent-routed B PRs on those pages have merged, so no two open PRs edit one page; it is one PR however many such sources the ledger collects.
The count is a floor: the sample is 36 of 1,447 blocks, and a ledger line logged after B-pub or B-maint has merged needs one more maintainer PR.

**A block feeding two pages is shrunk once.** Its ledger line names both pages, the first B PR to merge moves its part and leaves the block, and the second moves the rest and shrinks it.
Two B PRs therefore never shrink the same block in parallel.

### What Phase A landed

Sixteen PRs merged on 2026-12-01 UTC, from `d53efa274` to `baec6a373`: A1-agent and the fifteen A2 slices.
Re-run at `baec6a373` with [the script](#reproducing-the-figures), which reproduces the scoping figures exactly at `06e3e18da`:

| Blocks of ten lines or more, outside the exempt kinds | At `06e3e18da` | At `baec6a373` |
|---|---|---|
| Blocks | 1,447 | 735 |
| Lines they hold | 28,574 | 12,968 |
| Shell headers over ten lines | 300 of 369 | 179 of 371 |
| Longest shell header | 121, `scripts/agent/local-throttle.sh` | 67, `scripts/e2e/mirror-timing.sh` |

What a slice left long on purpose, each for a reason the next phase has to know:

- **Vendored files.** `scripts/agent/pr-mergeability-watch.py` (104-line header), `scripts/agent/pr-requeue-eligible.py` (74) and `scripts/docs/queue.py` (ten in-body blocks of ten lines or more) are held byte for byte by `make vendored-skills-check`.
  The two watch scripts are unmodified copies, so they shrink upstream and arrive by re-vendor; `queue.py` already carries a declared local edit in `scripts/ci/vendored-skills.tsv`, so a local shrink under a new declared digest is open to it too.
- **`cmd/agc/main.go`**, six blocks holding 106 lines, one of them a 25-line in-body block.
  A2-3 left the file alone because an open draft PR, #2084, rewrites it.
- **CRD type comments under `api/v2/`.** The exemption on [code-comments.md](../development/code-comments.md) names field godoc, and the type-level comments render into [`docs/reference/api.md`](../reference/api.md) the same way, so A2-ship kept them: 10 of the 15 long blocks left under `api/` sit in `api/v2/*_types.go`, the longest the 70-line one above `PodScheduling`.
- **Blocks the ledger holds.** A block whose rationale is [logged](#phase-b-ledger) stays long until Phase B moves it.

Three things the slices met that this plan did not predict:

- **A sweep repoints citations, so it does edit doc pages.** Shortening a comment moves every line below it, and backlog rows, this page and `docs/plan/security-audit-2026-11.md` cite source by `path:line`.
  The rule above says a slice edits no doc page but its ledger section; in practice each slice also repointed the citations into its own files.
- **A page cited from two slices conflicts in the merge queue.** The security audit cites every area, so the slices left it at base and one PR, #2523, repoints it after the last merge.
  Backlog rows were not pulled out the same way.
  Five were edited by more than one slice (Q1055 by four; Q448, Q1019, Q1440 and Q1449 by two), and so were `docs/plan/security.md` (three) and `docs/development/testing.md` (two).
  Three of the rows (Q1055, Q448, Q1019) conflicted in the queue: four textual conflicts across two PRs by the orchestrator's count during the run, each costing a rebase and a queue round.
  Phase B PRs that shrink blocks take the audit's route for any page or row more than one of them cites.
- **Most first reviews found a deleted reason.** About twelve of the fifteen first reviews (recalled from the run, not recounted) found either rationale whose only copy the diff removed or a rewritten comment that had become false, and each was put back before merge.
  A review that traced every non-test file losing ten or more comment lines caught them; a sampled one did not.

Left for slice Z to settle against [Done for the row](#done-for-the-row), counted at `baec6a373`: 12 in-body blocks of ten lines or more (the ten in `queue.py`, the one in `cmd/agc/main.go`, and one in `api/v2/conditions_impairing_test.go`), 68 doc comments of eighteen lines or more, and 238 headers over ten lines across all languages.
Whether each of the last two groups was named as kept by its slice's PR has not been checked.

### Phase B ledger

Each Phase A slice appends, under its own heading, one line per block whose unique rationale it left in place: `path:line`, how many lines, and the receiving page.
One heading per slice keeps parallel PRs out of each other's hunks.

#### A1

- `scripts/e2e/mirror-timing.sh:10`, 45 lines, `docs/operations/kata-dind-workloads.md`

#### A1-agent

#### A2-1

- `cmd/agc/internal/provisioner/provisioner.go:187`, 5 lines, `docs/design/03-api-contracts.md`
- `cmd/agc/internal/provisioner/nodeshutdown.go:27`, 6 lines, `docs/design/04-operational-flows.md`
- `cmd/agc/internal/provisioner/pod.go:190`, 4 lines, `docs/design/appendix-h-v2-api-decomposition.md`
- `cmd/agc/internal/provisioner/eviction_scaleset.go:239`, 4 lines, `docs/design/04-operational-flows.md`
- `cmd/agc/internal/provisioner/orphaned_scaleset.go:13`, 5 lines, `docs/design/04-operational-flows.md`
- `cmd/agc/internal/provisioner/abandoned.go:23`, 1 line, `docs/design/04-operational-flows.md`

#### A2-2

- `cmd/agc/internal/controller/autoscaler_verdict.go:9`, 13 lines, `docs/design/appendix-h-v2-api-decomposition.md`
- `cmd/agc/internal/controller/autoscaler_verdict.go:46`, 13 lines, `docs/design/appendix-h-v2-api-decomposition.md`
- `cmd/agc/internal/controller/doc.go:1`, 39 lines, `docs/design/05-security.md`
- `cmd/agc/internal/controller/runner_shared.go:95`, 11 lines, `docs/design/02-architecture.md`
- `cmd/agc/internal/controller/runner_shared.go:194`, 17 lines, `docs/design/04-operational-flows.md`
- `cmd/agc/internal/controller/runnerset_capacity.go:250`, 10 lines, `docs/design/04-operational-flows.md`
- `cmd/agc/internal/controller/runnerset_scaleset.go:616`, 13 lines, `docs/design/appendix-h-v2-api-decomposition.md`

#### A2-3

- `cmd/agc/internal/runnercore/hooks.go:68`, 14 lines, `docs/design/04-operational-flows.md`
- `cmd/agc/internal/runnerimage/reference.go:5`, 10 lines, `docs/design/05-security.md`
- `cmd/agc/internal/scalesetlistener/listener.go:75`, 7 lines, `docs/design/02-architecture.md`
- `cmd/agc/internal/scalesetlistener/listener.go:157`, 3 lines, `docs/design/03-api-contracts.md`
- `cmd/agc/internal/scalesetlistener/listener.go:994`, 3 lines, `docs/design/02-architecture.md`
- `cmd/agc/internal/scalesetlistener/listener.go:1960`, 7 lines, `docs/design/02-architecture.md`
- `cmd/agc/internal/token/manager.go:31`, 6 lines, `docs/design/02-architecture.md`

#### A2-4

- `cmd/gmc/test/e2e/worker_scaleset_recovery_test.go:18`, 27 lines, `docs/development/testing.md`
- `cmd/gmc/test/e2e/worker_drain_test.go:21`, 14 lines, `docs/development/testing.md`
- `cmd/gmc/test/e2e/worker_preemption_test.go:21`, 13 lines, `docs/development/testing.md`
- `cmd/gmc/test/e2e/provisioning_test.go:234`, 15 lines, `docs/development/testing.md`
- `cmd/gmc/test/e2e/github_e2e_test.go:785`, 11 lines, `docs/development/testing.md`
- `cmd/gmc/test/e2e/node_pressure_test.go:20`, 10 lines, `docs/development/testing.md`
- `cmd/gmc/test/utils/cni_enforcer.go:17`, 8 lines, `docs/development/testing.md`
- `cmd/gmc/test/e2e/github_e2e_test.go:633`, 5 lines, `docs/development/testing.md`
- `cmd/gmc/test/e2e/mirror_np_test.go:50`, 5 lines, `docs/development/testing.md`
- `cmd/gmc/test/e2e/e2e_suite_test.go:480`, 5 lines, `docs/development/testing.md`
- `cmd/gmc/test/e2e/hpa_pdb_test.go:117`, 5 lines, `docs/development/testing.md`

#### A2-5

- `cmd/gmc/internal/controller/agc_vpa.go:21`, 5 lines, `docs/design/appendix-e-capacity-planning.md`
- `cmd/gmc/internal/controller/egressproxy_controller.go:473`, 5 lines, `docs/development/kubernetes-conventions.md`
- `cmd/gmc/internal/controller/egressproxy_sharing.go:186`, 3 lines, `docs/design/appendix-h-v2-api-decomposition.md`
- `cmd/gmc/internal/controller/shared_networkpolicy.go:23`, 4 lines, `docs/design/network-architecture.md`

#### A2-6

- `scripts/docs/check-design-scope.py:6`, 3 lines, `docs/development/testing.md`
- `scripts/docs/check-doc-toc.sh:6`, 9 lines, `docs/development/testing.md`
- `scripts/docs/check-em-dash.sh:90`, 2 lines, `docs/development/documentation-standards.md`
- `scripts/docs/check-make-targets.py:4`, 16 lines, `docs/development/testing.md`
- `scripts/docs/check-page-density.sh:15`, 6 lines, `docs/development/documentation-standards.md`
- `scripts/docs/check-release-ladder.sh:8`, 13 lines, `docs/development/maintaining-backlog.md`

#### A2-7

- `scripts/dogfood/ci-identity-setup.sh:11`, 16 lines, `docs/operations/release.md` (the trust boundary of the CI gate's identity; its only other copy is an archived plan)
- `scripts/dogfood/delete.sh:7`, 15 lines, `docs/operations/release.md` (when to delete the dogfood cluster and what survives; no dogfood runbook exists outside `docs/plan/`)
- `scripts/dogfood/stop.sh:6`, 18 lines, `docs/operations/release.md` (same gap as `delete.sh`)
- `scripts/dogfood/wait-for-publish.sh:7`, 19 lines, `docs/operations/release.md`
- `scripts/dogfood/validate-release.sh:490`, 9 lines, `docs/operations/release.md`
- `scripts/dogfood/validate-release.sh:732`, 9 lines, `docs/operations/release.md`
- `scripts/dogfood/e2e-start.sh:100`, 28 lines, `docs/operations/p2p-image-distribution.md`
- `scripts/dogfood/setup.sh:136`, 7 lines, `docs/operations/reference-architectures.md`
- `scripts/dogfood/setup.sh:168`, 9 lines, `docs/operations/reference-architectures.md`
- `scripts/dogfood/e2e-mirror-clients.sh:132`, 7 lines, `docs/development/testing.md`
- `scripts/dogfood/e2e-mirror-clients.sh:270`, 4 lines, `docs/development/testing.md`
- `scripts/dogfood/setup-test.sh:609`, 10 lines, `docs/development/testing.md`

#### A2-8

- `scripts/ci/check-template-library.sh:8`, 31 lines, `docs/development/testing.md`
- `scripts/ci/check-tool-pins.sh:9`, 18 lines, `docs/development/testing.md`
- `scripts/ci/check-tools.sh:82`, 17 lines, `docs/development/bash-style.md`
- `scripts/ci/check-publish-digest.sh:8`, 13 lines, `docs/development/testing.md`
- `scripts/ci/check-uses-pinned.sh:9`, 6 lines, `docs/operations/release.md`
- `scripts/ci/workflow-acting-steps-test.sh:718`, 5 lines, `docs/development/testing.md`
- `scripts/ci/load-pins.sh:8`, 4 lines, `docs/development/dependency-updates.md`
- `scripts/ci/check-cosign-pin.sh:16`, 3 lines, `docs/development/dependency-updates.md`

#### A2-9

- `scripts/e2e/kind-load-image.sh:4`, 24 lines, `docs/development/kind-iteration.md`
- `scripts/e2e/kind-with-registry.sh:159`, 8 lines, `docs/development/kind-iteration.md`
- `scripts/manifest/check-dashboard-tables.py:19`, 5 lines, `docs/development/testing.md`
- `scripts/manifest/check-gha-cache-render.sh:11`, 5 lines, `docs/development/testing.md`
- `scripts/manifest/check-registry-mirror-catalog-deny.py:25`, 26 lines, `docs/development/testing.md`
- `scripts/manifest/check-registry-mirror-render.sh:10`, 8 lines, and `:39`, 6 lines, `docs/development/testing.md`
- `scripts/manifest/check-registry-mirror-wiring.py:15`, 27 lines, `docs/development/testing.md`
- `scripts/manifest/check-webhook-selectors.py:5`, 7 lines, `docs/development/testing.md`
- `scripts/manifest/check-webhook-versions.py:6`, 6 lines, `docs/development/kubernetes-conventions.md`
- `scripts/manifest/manifest-validate.sh:57`, 31 lines, `docs/development/testing.md`
- `scripts/manifest/sync-chart-crds.sh:69`, 14 lines, `docs/development/code-generation.md`

#### A2-10

- `scripts/release/check-candidate-covers-main.sh:13`, 12 lines, `docs/operations/release.md`
- `scripts/fetch/backfill-image-content.sh:5`, 13 lines, `docs/development/testing.md`
- `scripts/lib/registry-mirror.sh:23`, 9 lines, `docs/operations/kata-dind-workloads.md`
- `scripts/updatecli/cosign-release-sha256.sh:10`, 14 lines, `docs/development/dependency-updates.md`

#### A2-11

- `devtools/docs/roadmapcheck/main.go:1`, 98 lines, `docs/development/testing.md`
- `devtools/docs/emdash/main.go:1`, 44 lines, `docs/development/documentation-standards.md`
- `devtools/docs/doctoc/main.go:1`, 41 lines, `docs/development/documentation-standards.md`
- `devtools/monitoring/promqlcheck/main.go:1`, 31 lines, `docs/development/testing.md`
- `devtools/release/semverfloor/main.go:63`, 26 lines, `docs/operations/release.md`
- `devtools/e2e/endpointparity/derive.go:3`, 22 lines, `docs/development/kind-iteration.md`

#### A2-12

- `cmd/worker/worker_test.go:30`, 8 lines, `docs/development/testing.md`
- `cmd/probe/labelpatch.go:13`, 23 lines, `docs/development/testing.md`
- `test/fakegithub/main.go:58`, 25 lines, `docs/design/07-test-plan.md`
- `cmd/worker/main.go:5`, 33 lines, `docs/design/03-api-contracts.md`
- `scaleset/types.go:14`, 24 lines, `docs/design/03-api-contracts.md`
- `scaleset/client.go:567`, 7 lines, `docs/design/03-api-contracts.md`
- `broker/brokertest/server.go:367`, 7 lines, `docs/design/03-api-contracts.md`

#### A2-13

A `README.md` beside a manifest is named where its readers are that manifest's operators; none of those is on the published site.

- `.golangci.yml:64`, 6 lines, `docs/development/testing.md` (why `noctx` is not paired with `forbidigo`)
- `.golangci.yml:173`, 2 lines, `docs/development/testing.md` (the accepted `kubectl exec … sh -c` form of G204)
- `artifacthub-repo.yml:10`, 9 lines, `docs/operations/release.md` (the listing steps, which that page defers to this header for)
- `Makefile:1403`, 5 lines, `docs/development/dependency-updates.md` (why cosign's rule depends on a version-named sentinel)
- `claude-usage/compute_metrics.py:442`, 5 lines, `claude-usage/README.md` (a removal closes a row only once the other backlog home drops it)
- `claude-usage/compute_metrics.py:811`, 4 lines, `claude-usage/README.md` (the generated-YAML markers are held in two copies that scan different lengths; its `summary.json` section names only the vendor and symlink exclusions as shared)
- `claude-usage/compute_metrics.py:1165`, 2 lines, `claude-usage/README.md` (the gaps between prompts show no valley, so no idle threshold is natural)
- `claude-usage/make_charts.py:1401`, 3 lines, `claude-usage/README.md` (why the lines and words series are not indexed to a baseline)
- `deploy/athens/base/deployment.yaml:36`, 8 lines, `deploy/athens/README.md`
- `deploy/athens/base/networkpolicy.yaml:6`, 3 lines, `deploy/athens/README.md`
- `deploy/dogfood-e2e/base/resources.yaml:51`, 6 lines, `docs/operations/release.md` (why the e2e tenant opts in to `Observe`)
- `deploy/dogfood-e2e/base/resources.yaml:63`, 11 lines, `deploy/dogfood-e2e/README.md` (it holds the lower bound, not why CPU only or why 1500m)
- `deploy/dragonfly-core/seed-client.yaml:10`, 3 lines, `deploy/dragonfly-core/README.md` (the PKCS#8 requirement)
- `deploy/gha-cache/base/deployment.yaml:1`, 17 lines, `docs/operations/in-cluster-cache.md` (left as written; its own pointer is to a plan page)
- `deploy/monitoring/preview/exporter.py:274`, 7 lines, `deploy/monitoring/preview/README.md`
- `deploy/monitoring/prometheusrule.yaml:173`, 15 lines, `docs/operations/observability-alerting.md` (left as written)
- `deploy/registry-mirror/base/deployment.yaml:5`, 11 lines, `deploy/registry-mirror/README.md` (Service naming, the image's development config)
- `deploy/registry-mirror/base/deployment.yaml:26`, 6 lines, `deploy/registry-mirror/README.md` (`fsGroup`, node placement)
- `deploy/registry-mirror/base/networkpolicy.yaml:47`, 4 lines, `deploy/registry-mirror/README.md` (why mirror egress is unrestricted)
- `deploy/registry-mirror/components/dragonfly-backend/kustomization.yaml:7`, 12 lines, `deploy/registry-mirror/README.md`
- `deploy/templates/kata-dind/template.yaml:198`, 8 lines, `docs/operations/kata-dind-workloads.md` (the sidecar's CPU and memory split)
- `updatecli.d/cosign.yaml:3`, 5 lines, `docs/development/dependency-updates.md` (copies held to each other, and the one-substitution targets)
- `updatecli.d/syft.yaml:3`, 3 lines, `docs/development/dependency-updates.md` (why the pin is not `sbom-action`'s input)

#### A2-wf

- `.github/workflows/doc-links.yml:53`, 16 lines, `docs/development/testing.md`
- `.github/workflows/e2e-reusable.yml:200`, 15 lines, `docs/development/testing.md`
- `.github/workflows/pages.yml:318`, 12 lines, `docs/development/website.md`, whose § Versioned deploy (mike) says a symlinked alias would 404 where this block measures that it would not
- `.github/workflows/publish.yml:247`, 16 lines, `docs/operations/release.md`
- `.github/workflows/release-freeze-watch.yml:3`, 23 lines, `docs/operations/release.md`
- `.github/workflows/rung-order.yml:1`, 9 lines, `docs/development/testing.md`
- `.github/workflows/unit-test.yml:579`, 23 lines, `docs/development/testing.md`
- `.github/workflows/validate-candidate.yml:1`, 15 lines, `docs/operations/release.md`

#### A2-ship

- `api/apiconditions/conditions.go:611`, 4 lines, `docs/design/appendix-h-v2-api-decomposition.md`
- `api/apisidecar/sidecar.go:27`, 3 lines, `docs/design/appendix-b-worker-isolation.md`
- `api/v2/conditions_impairing_test.go:43`, 13 lines, `docs/design/appendix-h-v2-api-decomposition.md`
- `charts/actions-gateway/files/agc-tenant-role-rules.yaml:31`, 11 lines, `docs/design/05-security.md`; re-read its terms against the code before moving it, because "agent-pool" occurs nowhere else under `cmd/`, `api/` or `charts/`
- `charts/actions-gateway/files/gmc-tenant-secret-reader-rules.yaml:1`, 2 lines, `docs/design/05-security.md`
- `cmd/gmc/config/admission-policy/namespace-psa-guard.yaml:32`, 3 lines, `docs/development/kubernetes-conventions.md`
- `cmd/gmc/config/admission-policy/namespace-security-profile-guard.yaml:1`, 2 lines, `docs/design/05-security.md`
- `mk/gate-lists.mk:10`, 2 lines, `docs/development/testing.md`

## The two decisions

Both are the maintainer's, and neither is built by this plan.

### Should the ten-line header limit be gated?

A header is checkable by position, and on a newly added script every header line is an added line, so the diff-scoping weakness the row names (one line added to a long block reads as a one-line addition) does not apply to it.

| Measurement | Value |
|---|---|
| Standing tree, headers over ten lines | Shell 301 of 353, Python 32 of 34, YAML 58 of 94 |
| Files added in the 300 commits `fbaa708c4..06e3e18da` (2026-10-27 to 2026-11-29), header over ten lines as it stands now | Shell 19 of 32, Python 4 of 4, YAML 6 of 12 |
| The row's own window, 300 commits ending at `a79628a59` | Shell 23 of 34 |
| Sampled headers whose contract-and-usage lines alone exceed ten | 7 of 11, four of them by one line |

**The recommendation: gate it, on added files only, but not until A1 has rewritten the nine headers, and set the number from what those rewrites keep.** At ten it fires on about three new scripts in five, and the sample's readers marked over ten lines of contract and usage in seven of eleven headers: `release-delta.sh` keeps 25 lines of what it prints, `check-template-library.sh` 38 lines of assertions.
Either that usage belongs in a `usage()` heredoc rather than the header, in which case ten is right and the rewrites will show it, or ten is too low for a script with a real interface.
For the scripts that print their own header (`release-delta.sh` among them), the header *is* the `--help`, so a ten-line header and a full `--help` cannot both hold unless the help text moves into the script body.
The recommendation rests on that unresolved split; if A1 lands headers of ten lines or fewer without losing an invocation detail, gate at ten.
If it cannot, the rewritten headers give the number.
Gating the existing tree is not recommended at any number: 301 shell headers would need an exemption list longer than the gate.

#### What A1 landed

The nine rewritten headers, counted 2026-11-30 at `f54191f0c` as the run of `#` lines after the shebang:

| File | Header lines |
|---|---|
| `scripts/docs/check-plan-index.sh` | 8 |
| `scripts/docs/git-merge-roadmap.sh` | 16 |
| `scripts/ci/gate-list.sh` | 18 |
| `scripts/ci/git-merge-gate-lists.sh` | 18 |
| `scripts/dogfood/e2e-mirror-hits.sh` | 21 |
| `scripts/dogfood/e2e-mirror-validate.sh` | 22 |
| `scripts/e2e/chart-released-upgrade-check.sh` | 23 |
| `scripts/dogfood/validate-release.sh` | 48 |
| `scripts/e2e/mirror-timing.sh` | 67 |

One of nine is at ten lines or fewer.
`mirror-timing.sh` holds 45 lines of rationale [ledgered](#a1) for Phase B and is 22 without them.
The PR that landed them, #2500, gives the reason each of the other seven stays over ten: usage, environment variables and exit contract, and for `validate-release.sh` a block on what the script does to the production cluster.
So the condition the recommendation set for gating at ten, headers that short with no invocation detail lost, did not hold.
The recommendation's two remaining branches are a higher number read off this table, or moving usage into a `usage()` heredoc and keeping ten; declining the gate stays open to the maintainer as before.
A1 also corrects [the starting set](#the-starting-set)'s reading of `validate-release.sh`: that table counts 25 header lines as rationale with no other copy, and A1's claim-by-claim read against `docs/operations/release.md` found one sentence, which stayed in the header, so [the ledger](#a1) holds nothing for `release.md`.
The two merge drivers' `--help` kept every flag and argument and no longer prints the operational consequences (the silent fallback before setup, that the driver does not run in the merge queue), which are on the page the help now names.

### Should the Go two-line cap on added in-body comments be built as a `devtools/` tool?

`go/ast` separates a doc comment from one inside a function body, so the cap is decidable in Go and nowhere else in this tree.
Measured over the same 300-commit window, using `git blame` at `06e3e18da` with the 20 commits titled `(Q1433)` ignored, since those rewrote comment lines without adding them:

| Fires when an in-body block of more than N lines | N = 2 | N = 3 | N = 4 | N = 5 |
|---|---|---|---|---|
| Contains an added line: blocks (commits) | 99 (42) | 54 (33) | 31 (23) | 23 (17) |
| Is entirely added: blocks (commits) | 65 (32) | 24 (16) | 9 (9) | 7 (7) |

The standing tree has 842 Go in-body blocks over two lines.
The "contains an added line" row is what a diff-scoped gate sees and it would make an edit to a legacy block trim it; the "entirely added" row is new comments alone.

**The recommendation: build it, at N = 3 on blocks containing an added line, and fold the build into C-go.** At two it fires on 42 of 300 commits, one in seven, which reads as noise against a page that itself says to stop and ask at four.
At three it fires on 33, and every firing is either a new block over the page's limit or an edited block the page already says to trim when its code changes.
Firing on touched blocks rather than wholly new ones is what closes the one-line-into-a-long-block gap.
The recommendation rests on the blame figures, which assume the 20 sweep commits are the only comment rewrites in the window worth ignoring; another bulk rewrite there would inflate the touched row.
It also costs a maintainer merge, since a gate lands in `mk/gate-lists.mk`.

## Done for the row

Q1433 can be deleted when all of these hold, each read off a re-run of [the script](#reproducing-the-figures):

- Every Phase A slice and every Phase B slice has merged, and the [ledger](#phase-b-ledger) holds no line whose rationale has not reached its receiving page.
- No Go or Python in-body block is ten lines or more, and every header over ten lines is one a slice's PR named as kept, with its reason.
- Every doc comment of eighteen lines or more that remains was named as kept by its slice's PR.
- Both decisions are taken, and each is either a gate in `make check` or a sentence in `code-comments.md`'s § What enforces this saying it was declined and why.
- `code-comments.md`'s § Where this repo's comments stand carries re-measured figures.
  Its claim that the longest doc comment is the 98-line one above `Admit` was already false when this plan was measured (the block above `Admit` in `cmd/agc/internal/provisioner/admission.go` is 22 lines at `06e3e18da`), so slice Z corrects it whatever else changes.

The mechanical half has its own completion test, which the orchestrator's sweeps own and this page does not restate.
On completion, promote anything durable here into `code-comments.md`, then archive this plan per [maintaining-backlog.md](../development/maintaining-backlog.md#archiving-completed-plan-docs).

## Reproducing the figures

Save as `tmp/q1433/blocks.py` (gitignored) and run `python3 tmp/q1433/blocks.py --tsv tmp/q1433/blocks.tsv` at the repo root.
It prints the per-language, per-kind table and writes one row per block (`language`, `kind`, `lines`, `path`, `first line`), which every other table on this page was summed from.

```python
#!/usr/bin/env python3
"""Size whole-line comment blocks by kind, using the provenance gate's lexers."""
import collections, importlib.util, re, subprocess, sys

spec = importlib.util.spec_from_file_location("cp", "scripts/ci/check-comment-provenance.py")
cp = importlib.util.module_from_spec(spec); spec.loader.exec_module(cp)

MARKER = re.compile(r"^\s*(\+|go:|nolint|shellcheck\s|lint:|#?\s*shellcheck\s)")
GO_DECL = re.compile(r"^(func|type|var|const|package|import)\b")
SH_FUNC = re.compile(r"^\s*(function\s+[\w:.-]+|[\w:.-]+\s*\(\s*\))")
MK_TARGET = re.compile(r"^[\w./%$(){}-]+(\s+[\w./%$(){}-]+)*\s*::?(?!=)")
CRD_DIRS = ("api/", "cmd/agc/api/", "cmd/gmc/api/")
LIMIT = {"header": 10, "in-body": 2, "statement-ambiguous": 2}

def whole_line(lang, src_line, lineno):
    s = src_line.strip()
    if lang == "go":
        return s.startswith("//") or s.startswith("/*") or s.startswith("*") or s.endswith("*/")
    if lang == "shell" and lineno == 1 and s.startswith("#!"):
        return False
    return s.startswith("#")

def next_code(lines, i):
    while i < len(lines) and not lines[i].strip():
        i += 1
    return (i, lines[i]) if i < len(lines) else (i, "")

def go_func_ranges(lines):
    inside, start = set(), None
    for i, t in enumerate(lines):
        if start is None and t.startswith("func ") and not t.rstrip().endswith("}"):
            start = i
        elif start is not None and t == "}":
            inside.update(range(start + 1, i)); start = None
    return inside

def kind_of(lang, path, lines, first, last, ctx):
    _, nxt = next_code(lines, last + 1)
    code_before = any(l.strip() and not l.startswith("#!") and not whole_line(lang, l, k + 1)
                      for k, l in enumerate(lines[:first]))
    if lang == "go":
        if first in ctx["inbody"]:
            return "in-body"
        if not code_before and not nxt.startswith("package"):
            return "header"
        if path.startswith(CRD_DIRS) and lines[first].startswith(("\t", " ")):
            return "crd-field-exempt"
        if GO_DECL.match(nxt.lstrip()) or lines[first].startswith(("\t", " ")):
            return "doc"
        return "floating"
    if lang == "python":
        if ctx["doc"].get(first) == "module":
            return "header"
        if first in ctx["doc"]:
            return "doc"
        if not code_before:
            return "header"
        return "in-body" if lines[first][:1] in " \t" else "statement-ambiguous"
    if path.endswith("values.yaml") and path.startswith("charts/"):
        return "values-exempt"
    if not code_before:
        return "header"
    if lang == "shell" and SH_FUNC.match(nxt):
        return "doc"
    if lang == "make" and MK_TARGET.match(nxt):
        return "doc"
    return "statement-ambiguous"

def py_docstrings(src):
    import ast
    out = {}
    try:
        tree = ast.parse(src)
    except SyntaxError:
        return out
    for node in ast.walk(tree):
        if isinstance(node, (ast.Module, ast.ClassDef, ast.FunctionDef, ast.AsyncFunctionDef)):
            b = node.body
            if b and isinstance(b[0], ast.Expr) and isinstance(getattr(b[0], "value", None), ast.Constant) \
                    and isinstance(b[0].value.value, str):
                out[b[0].lineno - 1] = "module" if isinstance(node, ast.Module) else "def"
    return out

def blocks(path, lang, src):
    lines = src.split("\n")
    com = sorted({n for n, _ in cp.LEXERS[lang](src)})
    ctx = {"inbody": go_func_ranges(lines) if lang == "go" else set(),
           "doc": py_docstrings(src) if lang == "python" else {}}
    doclines = set()
    if lang == "python":
        hashes = {n for n, t in cp.python_comments(src)
                  if 0 < n <= len(lines) and lines[n - 1].strip().startswith("#")}
        doclines = {n for n, _ in cp.python_comments(src)} - hashes
    keep = [n for n in com if 0 < n <= len(lines) and (whole_line(lang, lines[n - 1], n) or n in doclines)]
    run = []
    for n in keep + [None]:
        if run and (n is None or n != run[-1] + 1):
            first, last = run[0] - 1, run[-1] - 1
            prose = sum(1 for k in run if not MARKER.match(re.sub(r"^\s*(//|#|/\*|\*)\s?", "", lines[k - 1])))
            if prose:
                yield first + 1, prose, kind_of(lang, path, lines, first, last, ctx)
            run = []
        if n is not None:
            run.append(n)

def main():
    files = subprocess.run(["git", "ls-files"], capture_output=True, text=True).stdout.split()
    rows = []
    for p in files:
        lang = cp.language(p)
        if not lang:
            continue
        try:
            src = open(p, encoding="utf-8").read()
        except (OSError, UnicodeDecodeError):
            continue
        if cp.GENERATED_HEADER_RE.search(src[:2000]):
            continue
        sub = "go-test" if p.endswith("_test.go") else lang
        for line, n, kind in blocks(p, lang, src):
            rows.append((sub, kind, n, p, line))
    if "--tsv" in sys.argv:
        with open(sys.argv[sys.argv.index("--tsv") + 1], "w") as fh:
            for r in rows:
                fh.write("\t".join(map(str, r)) + "\n")
    tally = collections.Counter()
    for sub, kind, n, p, _ in rows:
        tally[(sub, kind, "all")] += 1
        if kind in LIMIT and n > LIMIT[kind]:
            tally[(sub, kind, "over")] += 1
        if n >= 10:
            tally[(sub, kind, ">=10")] += 1
    print(f"{len(rows)} blocks in {len({r[3] for r in rows})} files")
    for k in sorted({(a, b) for a, b, _ in tally}):
        print(f"{k[0]:8} {k[1]:20} all={tally[k + ('all',)]:6} "
              f"over_limit={tally[k + ('over',)]:5} ge10={tally[k + ('>=10',)]:5}")

if __name__ == "__main__":
    main()
```

The window figures for the two decisions come from the same TSV.
For headers, a file counts as added when `git log --diff-filter=A --name-only fbaa708c4..06e3e18da` lists it.
For the Go cap, each Go in-body block over N lines is blamed with `git blame --porcelain --ignore-revs-file <file> HEAD -- <path>`, where the file lists the commits `git log --format=%H fbaa708c4..06e3e18da` titles with `(Q1433)`, and a block counts as touched when any of its lines' blamed commits is in `git rev-list fbaa708c4..06e3e18da`, and as entirely added when all of them are.

### The sample draw

`random.seed(1433)`, then `random.sample(frame, 36)`, where `frame` is the TSV's rows of ten lines or more outside the two exempt kinds, in the script's output order:

| Block | Lines | Unique | In `docs/` | History | Contract | Procedure | Restates | Where the docs copy is |
|---|---|---|---|---|---|---|---|---|
| `cmd/agc/internal/controller/integration/v2_restart_reclaim_test.go:87` | 15 | 0 | 5 | 3 | 7 | 0 | 0 | `operations/troubleshooting.md` |
| `cmd/worker/worker_test.go:26` | 12 | 4 | 0 | 0 | 8 | 0 | 0 | none |
| `.github/workflows/e2e-reusable.yml:523` | 11 | 0 | 2 | 4 | 5 | 0 | 0 | `development/testing.md` |
| `cmd/gmc/config/admission-policy/namespace-psa-guard.yaml:43` | 11 | 3 | 0 | 0 | 8 | 0 | 0 | none |
| `cmd/gmc/internal/scalesetscope/scalesetscope.go:53` | 10 | 0 | 4 | 0 | 6 | 0 | 0 | `design/05-security.md` |
| `devtools/agent/gothrottle/decide.go:200` | 10 | 0 | 5 | 0 | 5 | 0 | 0 | `development/testing.md` |
| `.github/workflows/rung-order.yml:1` | 18 | 3 | 3 | 3 | 6 | 0 | 3 | `design/04-operational-flows.md` |
| `broker/crypto.go:36` | 10 | 0 | 0 | 0 | 10 | 0 | 0 | none |
| `scripts/dogfood/workers-test.sh:2` | 11 | 0 | 5 | 1 | 5 | 0 | 0 | `development/testing.md`, `operations/troubleshooting.md` |
| `devtools/docs/roadmapcheck/badges.go:12` | 23 | 0 | 15 | 0 | 8 | 0 | 0 | `development/website.md` |
| `cmd/gmc/internal/controller/agc_vpa.go:16` | 12 | 3 | 5 | 0 | 4 | 0 | 0 | `design/02-architecture.md`, `design/appendix-e-capacity-planning.md` |
| `artifacthub-repo.yml:1` | 21 | 0 | 5 | 0 | 5 | 11 | 0 | `operations/release.md` |
| `scripts/ci/check-path-filters.sh:105` | 12 | 0 | 3 | 0 | 9 | 0 | 0 | `development/testing.md` |
| `cmd/agc/internal/provisioner/abandoned_rerun_internal_test.go:259` | 14 | 0 | 10 | 0 | 4 | 0 | 0 | `design/04-operational-flows.md`, `design/02-architecture.md`, `development/testing.md` |
| `scripts/ci/workflow-acting-steps-test.sh:55` | 12 | 5 | 5 | 0 | 2 | 0 | 0 | `development/testing.md` |
| `scripts/fetch/retry.sh:2` | 17 | 0 | 6 | 0 | 11 | 0 | 0 | `development/testing.md`, in part |
| `cmd/agc/internal/controller/integration/drain_eviction_test.go:237` | 10 | 0 | 7 | 0 | 3 | 0 | 0 | `design/04-operational-flows.md` |
| `scripts/ci/check-template-library.sh:2` | 65 | 20 | 6 | 1 | 38 | 0 | 0 | `operations/runner-template-library.md` |
| `scripts/release/release-delta.sh:2` | 31 | 0 | 6 | 0 | 25 | 0 | 0 | `operations/release.md`, `development/maintaining-backlog.md` |
| `broker/brokertest/server.go:267` | 11 | 0 | 3 | 0 | 8 | 0 | 0 | `design/03-api-contracts.md`, weakly |
| `cmd/proxy/shutdown_test.go:184` | 10 | 0 | 5 | 0 | 5 | 0 | 0 | `operations/troubleshooting.md`, `operations/node-shutdown-budgets.md`, `design/02-architecture.md` |
| `scripts/docs/queue.py:1298` | 19 | 5 | 0 | 5 | 9 | 0 | 0 | none |
| `cmd/gmc/internal/controller/actionsgateway_v2_builder.go:27` | 14 | 0 | 8 | 2 | 4 | 0 | 0 | `design/appendix-h-v2-api-decomposition.md` |
| `scripts/go/check-codegen-drift-test.sh:2` | 28 | 0 | 5 | 5 | 18 | 0 | 0 | `development/testing.md` |
| `.github/workflows/security-scan.yml:375` | 13 | 0 | 9 | 0 | 4 | 0 | 0 | `development/testing.md` |
| `cmd/agc/internal/scalesetlistener/listener.go:296` | 12 | 0 | 3 | 0 | 9 | 0 | 0 | `design/04-operational-flows.md` |
| `scripts/e2e/chart-reinstall-check.sh:2` | 49 | 0 | 27 | 7 | 11 | 4 | 0 | `development/testing.md`, `development/kubernetes-conventions.md`, `design/05-security.md`, an archived plan |
| `cmd/agc/internal/controller/integration/q422_quota_admission_test.go:77` | 14 | 3 | 2 | 0 | 6 | 0 | 3 | `design/04-operational-flows.md` |
| `scripts/e2e/autoscaler-cluster.sh:2` | 35 | 0 | 26 | 0 | 9 | 0 | 0 | `development/testing.md` |
| `cmd/gmc/internal/logtest/logtest.go:34` | 17 | 0 | 5 | 0 | 12 | 0 | 0 | `development/testing.md` |
| `cmd/agc/internal/provisioner/provisioner.go:97` | 13 | 0 | 2 | 0 | 9 | 2 | 0 | `design/03-api-contracts.md` |
| `cmd/gmc/test/e2e/hpa_pdb_test.go:132` | 10 | 0 | 4 | 1 | 5 | 0 | 0 | an archived plan only |
| `scripts/docs/check-em-dash.sh:2` | 37 | 0 | 16 | 4 | 11 | 0 | 6 | `development/documentation-standards.md`, `development/testing.md` |
| `scaleset/types.go:77` | 11 | 0 | 2 | 4 | 5 | 0 | 0 | `operations/troubleshooting.md`, an archived plan |
| `cmd/agc/internal/provisioner/provisioner.go:1220` | 23 | 0 | 13 | 0 | 10 | 0 | 0 | `design/04-operational-flows.md`, `design/02-architecture.md` |
| `scripts/manifest/check-registry-mirror-render.sh:2` | 53 | 26 | 2 | 0 | 11 | 0 | 14 | `development/testing.md` |
