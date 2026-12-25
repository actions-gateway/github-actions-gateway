---
name: release
description: Promote a validated release candidate to a stable tag and finish the release. Use when asked to "tag the release", "promote the candidate", "ship vX.Y.Z", "cut the stable release", or to finish or complete a release already tagged. Covers the pre-flight that binds only at a stable tag, the freeze check, tagging, publish verification, and every post-tag step through to operator hand-off. Expects a candidate that has already passed dogfood validation, which the release-candidate skill produces.
---

# Promote a candidate to a stable release

[`docs/operations/release.md`](../../../docs/operations/release.md) is the procedure and stays canonical.
This skill is the order, the checks that discriminate, and the traps that have cost a release.

Start from a candidate the `release-candidate` skill has validated.
If none has passed, stop and cut one: a stable tag is not the place to discover a defect, and it cannot be moved once published.

**A stable tag does more than a candidate.** It publishes the docs site as a new version, moves the `stable` alias and the root redirect, and arms the released-chart e2e gate that every future PR pulls from.
A broken chart publish on a prerelease affects nobody; on a stable tag it reddens everyone's CI until it is repaired.

## 1. The pre-flight that binds only here

The first candidate ran these during its validation wait and recorded each verdict with its commit.
Here they publish, so **re-read each from that commit**: a recorded verdict reads as done long after the thing it checked has changed, which is how the 1.5 marketing reconciliation missed a shipped cross-tenant guard that reached no surface at all.
Record the re-read in the release plan doc.

- **API surface and operator caveats**: `api-surface-since.sh <sha>` and `operator-caveats-since.sh <sha>`.
  Read the **new sections** rather than the bullet count, and confirm each caveat is in the notes.
- **Marketing questions 1–2, roadmap and `features.md`, announce-bar highlight**: `git log <sha>..origin/main`.
  Work that shipped since needs a `features.md` line; `publish.yml` fails the release if the rendered banner does not name this version.
- **In full, because neither reduces to a diff here**: competitor claims (`scripts/docs/check-comparison-stamps.sh --report`), which age with upstream releases, and `make roadmap-check`, since the queue moves on its own.
- **The notes' Validation section names the candidate that actually passed**, not an earlier one.
- **The vulnerability policy, again, on the commit being tagged**: `scripts/release/check-vuln-policy.sh origin/main`.
  The candidate's pass covered a scan from its own day, and an hour-long validation plus the wait for approval is time for an advisory to land; refresh the Security section's inherited totals and excused CVEs from this run.

## 2. Check the freeze before tagging

A candidate's validation covers the tree it was cut from.
Anything merged after it that moves an artifact makes the verdict describe something other than what ships.

```bash
scripts/release/check-artifact-unchanged.sh <validated-candidate-sha> origin/main
```

**The rule is byte-identical artifacts, not "docs only".** Doc changes are unavoidable here, because the validation verdict does not exist until the candidate is tagged, so the notes' Validation section is necessarily written afterwards.
But the labels do not line up: `charts/actions-gateway/README.md` is markdown that ships inside the chart tarball.

Exit 1 means the tag would ship something no candidate validated.
Revert it, or cut and validate another candidate.

## 3. Bump the pins, then tag

**The pin bump lands before the tag**, because the site builds each version from its own tag and a bump landing afterwards never reaches that release's page.
`check-release-pins.sh` accepts a release that has a candidate and no stable tag yet, which is what makes early pinning possible.

```bash
make release-pins-check
```

It accepts the *current* release too, so green is not evidence the bump landed.
Read the version it prints.
Reset the image digests in the install commands to placeholders in the same change ([release.md § 7](../../../docs/operations/release.md#7-bump-the-pinned-release-in-the-docs)).

**Then run the checks the tag binds, with the tag simulated**, from a branch at `origin/main`:

```bash
make pre-tag-check VERSION=vX.Y.Z
```

It must pass.
The pin and roadmap gates read the newest stable tag, so on their own they pass until the tag exists and then fail every PR.

Then tag, and check where the tag points before pushing:

```bash
git tag -a vX.Y.Z origin/main -m "Release vX.Y.Z"
git rev-parse "vX.Y.Z^{commit}" && git rev-parse origin/main   # must match
git push origin vX.Y.Z
```

Creating and pushing are two moments.
A leftover tag from an earlier attempt makes `git tag -a` fail so an `&&` chain skips the push, while a bare `git push` sends the stale one, and a published Release **locks its tag to one commit**.
`v1.5.0-rc.2` was lost exactly this way ([postmortem](../../../docs/postmortems/2026-08-15-rc2-tagged-a-stale-commit.md)).

If a guard denies the push, hand the command over and say the tag already exists locally so nobody creates a second.

## 4. Verify what published

Green jobs are not the check: a Release with zero assets still shows five green image jobs.

```bash
gh api repos/<owner>/<repo>/releases/tags/vX.Y.Z --jq '{draft, prerelease, asset_count: (.assets|length)}'
make verify-release VERSION=vX.Y.Z > tmp/verify.log 2>&1; echo "EXIT=$?"
```

Want `draft: false`, `prerelease: false`, and the full asset count.

**The provenance digest is the check that discriminates.** Signatures prove who built it; only the digest proves *what* was built, and it is the one check that would have caught the stale-commit candidate while all seven signatures passed.
`gh attestation verify` prints nothing when redirected, so read `--format json` and compare `sourceRepositoryDigest` against the tagged commit.
If it prints nothing for more than two minutes, stop it and re-run after `export DOCKER_CONFIG=$(mktemp -d); ln -s ~/.docker/cli-plugins "$DOCKER_CONFIG/cli-plugins"`: a hung Docker credential helper has stalled it.

`make_latest` is a write parameter GitHub does not echo back, so a `null` there proves nothing.
Ask `/releases/latest` which tag it names.

## 5. Finish the notes, then the site

**The `Container images` section can only be written now**, because the index digests do not exist until the pipeline has run.
Resolve them from the registry rather than transcribing:

```bash
docker buildx imagetools inspect ghcr.io/<owner>/<image>:vX.Y.Z --format '{{.Manifest.Digest}}'
```

These are index digests, one ref serving both architectures.
SBOM attestations bind to **per-arch** digests instead, so swapping them looks like a missing attestation.

Land that in `docs/releases/vX.Y.Z.md`, then reconcile it against what actually published rather than re-reading what you typed:

```bash
scripts/release/check-release-digests.sh vX.Y.Z
```

**The four prose passes ran at the first candidate; re-run them over what changed since**, the Validation and `Container images` sections above all, in order: `verify-claims`, `readability`, `deslop`, then `semantic-remediation` last ([release.md § The prose passes](../../../docs/operations/release.md#the-prose-passes)).

Then publish the body.
This works because immutability freezes assets and the tag but leaves title and notes editable:

```bash
gh release edit vX.Y.Z --notes-file <(scripts/release/render-release-body.sh docs/releases/vX.Y.Z.md)
```

**Publish through the renderer, never the file.** `md-reflow-check` keeps the note at sentence-per-line, and comment-flavour GFM turns each of those newlines into a `<br>`: `v1.5.0` published with 59 of them.
The renderer joins paragraphs, list continuations and quote bodies and leaves structure alone.
`make release-notes-check` covers the rest of what a machine can settle here; [release.md § Checks that stay human](../../../docs/operations/release.md#checks-that-stay-human-and-why) records what was measured and deliberately left to you.

**Then republish the version's docs.** Landing the pin bump on `main` fixes `make check` and the `dev` docs and nothing else, so this step is skipped only when step 3's bump made it into the tag's own tree:

```bash
git switch -c release-X.Y vX.Y.Z
git cherry-pick <the pin-bump commit from main>
git diff --stat vX.Y.Z..release-X.Y     # the bump and nothing else
git push -u origin release-X.Y
gh workflow run pages --ref main -f version=X.Y.Z -f alias=stable -f set_default=true -f docs_ref=release-X.Y
```

Anything else on that branch publishes as documentation of a release that never shipped.
Keep the branch: it is the backport line patch releases want.

```bash
make verify-published-docs VERSION=vX.Y.Z
```

This reads the **live site**, which `release-pins-check` cannot: that one reads the working tree.
Three of the four releases before 1.5.0 published the previous version's install command as their landing page, and no working-tree gate saw it.

## 6. Mark the plan shipped, first thing

Tagging arms `plan-index-check`, which fails every PR in the repo until the release's plan row reads shipped.
It is not a missed step: the tag is the fact and the cell is the claim, so the row cannot say so earlier.
Any other gate that goes red on the tag is one `make pre-tag-check` should have caught, so add it there.

Mark the row shipped, naming the tag and the candidate that validated it, and archive the plan if no Queue row still links to it.

## 7. Hand off, and close the loop

Operators install from the published OCI chart with the digests pinned by `--set` ([install.md](../../../docs/operations/install.md)).
The digests from step 5 are the input.

Then report what shipped, with the evidence rather than an assertion: the validation legs, the artifact checks, and the published-docs verdict.
Offer a retrospective — a release that took more than one candidate has earned one, and the findings that matter are the ones nothing gated.
