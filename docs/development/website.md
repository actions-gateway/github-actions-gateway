# Documentation website

The public documentation + marketing site, served at the custom apex domain [`actions-gateway.com`](https://actions-gateway.com/) and built from the `docs/` tree with [MkDocs Material](https://squidfunk.github.io/mkdocs-material/).

- Config: `mkdocs.yml` · theme overrides: `overrides/` · styles + scripts: `docs/stylesheets/extra.css`, `docs/javascripts/extra.js`
- Deployed by `.github/workflows/pages.yml` as a **versioned tree** (see [§ Versioned deploy](#versioned-deploy-mike)): the site tracks the latest **stable release**, with the unreleased `main` docs available as an opt-in `dev` version.
  Pull requests only build/validate (never publish).

## Custom domain

The site is served from the apex domain **`actions-gateway.com`** (purchased 2026-06; replaced the original `actions-gateway.github.io/github-actions-gateway/` project-page subpath).
Two pieces keep the domain bound to the Actions-based Pages deploy:

- **`docs/CNAME`** — contains the bare domain `actions-gateway.com`.
  MkDocs copies `docs_dir` root files verbatim into each built version, and the `pages.yml` `publish` job **re-asserts it at the artifact root** (`mike` does not keep a root `CNAME`).
  Without a root CNAME, an Actions deploy would clear the custom domain.
  Don't delete or rename it.
- **`site_url: https://actions-gateway.com/`** in `mkdocs.yml` — drives canonical URLs, `sitemap.xml`, and Open Graph / social meta, and roots the site at `/` (no more `/github-actions-gateway/` base path).

DNS (managed at the registrar): four apex `A` records → GitHub Pages `185.199.108–111.153`, matching `AAAA` records, and a `www` `CNAME` → `actions-gateway.github.io`.
The repo Pages custom domain is set server-side (`gh api -X PUT repos/{owner}/{repo}/pages -f cname=actions-gateway.com`), which provisions a Let's Encrypt cert; "Enforce HTTPS" is enabled once the cert reads `approved`.
**DNSSEC and org-level domain verification remain optional future hardening — not yet done.**

(The original build plan and decision log is `docs/plan/website.md`; this doc is the durable how-to-maintain reference.)

## The announce bar

The strip at the top of every page ("vX.Y.Z is here…") is the `announce` block in [`overrides/main.html`](../../overrides/main.html).
Its **version is derived, not hand-written**: the MkDocs hook [`hooks/release_version.py`](../../hooks/release_version.py) resolves it at build time and exposes it to the template as `config.extra.release.version`.

| Source | When it applies |
|---|---|
| `$GAG_DOCS_RELEASE` | Set explicitly. An escape hatch for builds with no git history (a source tarball) and for exercising the template by hand. |
| Highest stable `vX.Y.Z` git tag | The normal path. "Stable" is the same test `publish.yml` and `pages.yml` share: a SemVer core of `0.x`, or any `-` suffix (`-rc`/`-alpha`/`-beta`), is a prerelease. |
| Nothing resolvable | The banner drops the version claim and links to the releases page, rather than guessing. |

It names the **newest** release, not the version being built, because the bar is site chrome: a visitor reading older docs wants to know what the current release is.
That is also why `pages.yml` pins `overrides/` to the current checkout when seeding (see [§ Seeding](#seeding-already-released-versions)).

The one hand-written part is the optional per-release **highlight** prose, and it is guarded by a `highlight_for` version in the same template.
The highlight renders only while `highlight_for` names the resolved release, so forgetting to refresh it degrades the bar to a release-notes link instead of pairing a new version with the previous release's headline.
Refreshing it is an optional pre-flight step in [release.md](../operations/release.md#1-pre-flight).

Why this is derived at all: a stable tag's `docs/` are published as they stood at the tag, so a page that is wrong at tag time stays wrong under that version and no later fix to `main` reaches it.
The banner's version is derived so it cannot be one of them.
Every stable tag missed the manual bump: `v1.0.0` shipped saying *"Alpha, pre-1.0"*, and `v1.1.0` and `v1.2.0` both said *"v1.0.0 is here"* (Q393).
`publish.yml`'s `announce-bar` gate now builds the site at the tag and asserts the **rendered** bar names it, so a broken hook or template fails the release before any image is pushed.

Both workflows check out with `fetch-depth: 0` for this reason: a default depth-1 checkout fetches no tags, and the bar would render the version-free fallback.
Locally, `make docs-serve` and `make docs-build` resolve tags from your checkout, so run `git fetch --tags` if the bar looks stale.
To see what the bar will name without building the site:

```bash
python3 hooks/release_version.py
```

The tag-selection rules (numeric ordering, prerelease exclusion, the `$GAG_DOCS_RELEASE` override, degrading to `""` outside a repository) are asserted by `scripts/docs/release-version-hook-test.sh`, which `make check` runs via `make scripts-test`.

## Marketing badges

Five small pills annotate the capability index and the roadmap, four of them in use.
They share one geometry rule in [`extra.css`](../stylesheets/extra.css) and differ only by hue, because each answers a different question about a capability and a reader has to tell them apart at a glance.

| Badge | Says | Where the fact lives |
|---|---|---|
| `gag-v2-badge` | needs the `v2` API | the bullet, hand-written |
| `gag-maturity-badge` | the API shape is still under its first stability contract; unused since `v2` went GA | the bullet, hand-written |
| `gag-release-chip` | the release this roadmap item blocks | `docs/queue/`, injected at build time |
| `gag-tier-badge` | reaches only one acquisition tier | the bullet, bound to a backlog row |
| `gag-new-badge` | arrived in a named release | the bullet, expired by a gate |

Two of them expire on their own, which is what makes them safe to write.
Rules 9-11 of [`devtools/docs/roadmapcheck`](../../devtools/docs/roadmapcheck/badges.go) enforce it, and `scripts/docs/check-roadmap-test.sh` pins every removal case.

### The maturity badge

At `v2` GA the whole API is under the GA contract (backward-compatible, effectively frozen; [the ladder](../plan/v2-api.md#api-maturity--graduation-v2alpha1--v2beta1--v2)), so no `v2` field has a shape still under a first stability contract and no bullet carries the badge.
A field that is young on a GA API is not that: say so with `gag-new-badge`, or in the bullet's own words.
The class stays defined for the graduation of a later API version, which would be the next time the sentence in the table is true of something.

### The release chip

The release a roadmap bullet names is **derived, never typed**.
[`hooks/release_gates.py`](../../hooks/release_gates.py) reads the `X.Y-gate` labels out of each item's frontmatter in `docs/queue/`, follows each bullet's existing `<!-- q:QN -->` annotation, and injects the pill:

```markdown
- **[Bind each runner set to a GitHub runner group](plan/archive/release-1.5.md)** <!-- q:Q712 -->
```

renders with a `1.5` pill beside the title, and loses it the day the label comes off.
The page states no version anywhere, so no version on it can be stale.
That was the failure of the prose form, where three of twenty-three bullets said *"Gating the 1.5 release"* and a punt that dropped the label left the page naming that release (Q770).

To see what the chips will read without building the site:

```bash
python3 hooks/release_gates.py docs
```

### The tier badge

A shipped capability that reaches only one acquisition tier carries `gag-tier-badge` plus a `<!-- tier:QN -->` annotation naming the backlog row tracking the port.
The gate then removes it on parity, by the same signal the roadmap uses: this repo deletes a row when its work ships, so a badge naming a row that no longer exists is a caveat the code outgrew.

The badged bullet must also link a page under `operations/`.
A tier limitation an operator cannot read about anywhere else is a marketing claim with nothing behind it.

**No badge means both tiers.** That is why the badge is written only where the gap is real: adding *"both acquisition tiers"* to every other bullet is the prose version of the same fact, and it is the one that goes stale.

### The new-in-release chip

`gag-new-badge` reads `new in X.Y`, and is **declared by the pull request that ships the capability**.
It is never backfilled: absence means "not new", the only reading that works on a page written after 1.0-1.2 already shipped.

What makes it safe to add is that nobody has to remember to remove it: the gate expires a chip once it trails the current release by more than `-max-chip-age` (one, so a chip survives the release it names and the one after).
A chip naming a release that has not shipped yet is fine, since the declaring PR lands before the tag.
A chip from a previous major goes with the major.

The current release is resolved by `resolve_release_tag` ([`scripts/lib/common.sh`](../../scripts/lib/common.sh)), shared with `check-release-pins.sh` so both gates mean the same thing by "the current release".
Without a tag, as on a fresh fork, the checker reports that it skipped the rule rather than passing quietly.

## Versioned deploy (mike)

The published site is a **versioned tree** managed by [`mike`](https://github.com/jimporter/mike) (Q238), not a single copy of `main`.
Each version is a full built copy under its own path on the `gh-pages` branch, and Material renders a **version selector** from `mike`'s `versions.json` (`extra.version.provider: mike` in `mkdocs.yml`):

| Version | Source | Selector entry | Indexed |
|---|---|---|---|
| `stable` (alias of the latest release, e.g. `1.1.0`) | the stable `vX.Y.Z` tag | default — root `/` redirects here | yes |
| older releases (`1.0.0`, …) | each stable `vX.Y.Z` tag | listed, reachable via the selector | yes |
| `dev` | the `main` branch | opt-in via the selector, titled "dev (main)" | no (`robots.txt` disallows `/dev/`) |

`stable` is the default, so a visitor lands on the latest **released** docs — a feature merged to `main` but not yet in a tagged/released chart appears only under the opt-in `dev` version, never as "Available now" on the released site.

**What deploys when** (`.github/workflows/pages.yml`):

- **push to `main`** → `mike deploy dev` (refreshes the unreleased `dev` docs).
- **stable `v*` tag push** → re-runs `pages.yml` as a `workflow_dispatch` on **`main`** with `docs_ref` set to the tag (the `handoff` job), which deploys that release's docs, and **only if it is the highest released version** also moves the `stable` alias + the default root redirect to it (`mike set-default stable`).
  This is the same tag push that runs `publish.yml`.
  The `handoff` job computes the version, alias and default with [`tag-deploy-inputs.sh`](../../scripts/pages/tag-deploy-inputs.sh), because a dispatch with an explicit version applies its alias verbatim.
  It dispatches on `main` rather than the tag because the stable tag's own run failed the live check at `v1.9.0`, `v1.10.0`, `v2.0.0` and `v2.0.1`, as a tag push for the first two and a dispatch on the tag ref for the last two, and a `main` dispatch of the same commit passed it each time (Q1355).
  That is five runs with no controlled test, and why Pages serves the previous tree is not known; the first stable tag cut after this change is the test.
- **prerelease tag** (`0.x`, `-rc`/`-alpha`/`-beta`) → **no deploy** (the same prerelease test `publish.yml` uses, Q293).
- **`workflow_dispatch`** → deploys the `version`/`alias` inputs verbatim (or derives from the ref when blank) — used for **seeding** already-released versions and manual redeploys.
  The `docs_ref` input picks which ref the docs *content* is built from, independently of the ref the workflow logic runs from (see § Seeding below).

**Backports don't demote the site.** A patch cut for an older supported line (e.g.
`v1.2.5` released *after* `v1.3.0`) publishes/updates its own `1.2.5` version but leaves `stable` on `1.3.0` — the deploy claims `stable` only when the pushed tag is the highest released version.
That backport must be tagged off the release line, not off feature-ahead `main`; see [release.md § Patch releases and backports](../operations/release.md#patch-releases-and-backports).

**A tag freezes what that version says, including its version pins.** This is the same trap the announce bar escaped by deriving its version ([§ The announce bar](#the-announce-bar)): anything wrong in the tag's tree publishes permanently under that version, and no later fix to `main` reaches it.
The install pins are the case still paying for it.
They can only be bumped *after* the tag exists, because `check-release-pins.sh` compares them for equality with the newest stable tag, so three of the four releases since `1.0.0` published the previous version's `helm install --version` as their landing page.
The bump therefore lands twice: on `main`, and on a `release-X.Y` branch cut from the tag, which is then republished over the version via `workflow_dispatch` with `docs_ref`.
The procedure is [release.md step 7](../operations/release.md#the-bump-on-main-does-not-reach-the-published-release), and `make verify-published-docs VERSION=vX.Y.Z` ([verify-published-docs.sh](../../scripts/release/verify-published-docs.sh)) is what says the republish worked.

That check reads each page's `<article>` and nothing around it, because the chrome is deliberately *not* the version being read: the announce bar names the newest release site-wide, so a correct `/1.1.0/` page announces a later one.
A theme change that renames or drops `<article>` therefore fails it rather than quietly reducing it to scanning nothing.

Pages source stays **"GitHub Actions"**: `mike` maintains the tree on `gh-pages`, and the `publish` job serves that whole tree as the Pages artifact.
`--alias-type=copy` makes `stable/` a real directory rather than a symlink.
That is robustness, not a requirement: a symlinked alias would not 404, because `actions/upload-pages-artifact` tars with `--dereference --hard-dereference` and so materialises a symlink into the artifact (measured 2026-08-27 at v1.0.0, v2.0.0, v3.0.1 and the pinned v5.0.0).
The flag stays so the alias holds if the action ever drops those flags, and `verify-pages-artifact.sh` passes a symlinked alias for the same reason.

### What the publish job verifies, and why it takes two checks

A deploy can go wrong on either side of the upload, and the two failures look identical from outside: the site keeps serving the previous release while the run reports success.
So the job checks both sides (Q1000).

**Before the upload**, [`verify-pages-artifact.sh`](../../scripts/pages/verify-pages-artifact.sh) asserts the assembled `_site` carries the version this run built: an `X.Y.Z/index.html`, a `versions.json` listing it, and the alias `mike` actually claimed sitting on that version.
Until then the step asserted only that `_site/index.html` and `_site/CNAME` existed.
Both are true of a stale version tree, so a run that archived the wrong commit would have passed its own verification.
The alias half is a separate assertion because `mike` writes the version and the alias in two commits, so a run genuinely passes through a tree that lists the new version with `stable` still on the previous one (`gh-pages` `5f8cd7940` is that state, from the `v1.6.0` run).

On a stable tag it does not stop at the claim.
Which alias the run claimed is reported by the same step the check audits, and that step decides it from `mike list`: a `mike list` that fails or changes shape leaves `highest` empty, so it takes its backport branch, never moves `stable`, and reports an empty claim.
An assertion that keys on the claim is switched *off* by that rather than failed by it, and the run goes green with `/stable/` on the previous release.
So when the ref says this is a stable tag, the check ranks the artifact's own `versions.json` and requires the alias on the highest release itself, along with a page behind it.
The two inputs it uses, the git ref and the `.version` fields, share no derivation with the step's.

**After the deploy**, [`verify-pages-live.sh`](../../scripts/pages/verify-pages-live.sh) reads the site and polls until it serves the version, on a five-minute budget.
The budget bounds when the last attempt may *start*, not when the step ends, so a request already in flight can carry the run a little past it.
No assertion over `_site` can stand in for this, and `v1.6.0` is the proof.
Every tree-side signal in that run was correct: `mike` pushed the right commit, `git archive` picked it up, the uploaded artifact carried `1.6.0` with the `stable` alias, and the Pages deployment reported success and became the active one.
The site served `1.5.0` for roughly 25 minutes regardless, until a manual republish.
Re-reading the retained artifact afterwards is what settled it, so the failure was on the serving side and nothing the run could assert about its own tree would have caught it.
Every stable tag through `v1.10.0` failed the same way, and every one was a deploy from a tag push, which is why a tag push now hands its deploy to a dispatch (§ above).
Each poll uses a fresh query string, because Pages caches on the full URL and re-reading one URL reports whatever the edge already holds.

`dev` is excluded from the live check.
Its version id is in `versions.json` before the run starts, so there is no assertion there that could go red, and a check that cannot fail on every push to `main` is worse than no check.

This is not `make verify-published-docs`, which reads the version *pins inside* the published pages.
A stable tag's own tree carries the previous release's pins by design, so that gate is expected to fail until the [step 7](../operations/release.md#the-bump-on-main-does-not-reach-the-published-release) republish and cannot run inside the tag's own publish job.

### The deploy is attempted three times

`actions/deploy-pages` finds its artifact by listing the run's artifacts, once, and that listing can lag the upload that just finished.
The step then fails with `Found 0 artifact(s)` and `No artifacts named "github-pages" were found`, though the artifact is there.
Between 2026-11-24 and 2026-12-25 that failed 23 of 199 pushes to `main`, and a `Deployment failed, try again later.` error failed three more.
Nothing re-runs the job, so each one left `dev` stale until the next merge.
Upstream has it as [deploy-pages#451](https://github.com/actions/deploy-pages/issues/451), with a fix proposed in [#455](https://github.com/actions/deploy-pages/pull/455) and in no release as of v5.0.1.

So `publish` makes up to three attempts, 30 and then 60 seconds apart, and only the last can fail the job.
A first attempt that works costs no extra time.
A seeded or tagged release deploys through the same job, so it gets the same retry.

- **A warning annotation on a green run** means an earlier attempt failed and a later one deployed the site.
- **A red run** means all three failed.
  Start a new run rather than re-running the failed job: a re-run uploads a second artifact into the same run, and the lookup then fails with `Multiple artifacts named "github-pages"`.
  For `dev`, that is `gh workflow run pages.yml --ref main`; for a release, dispatch with the failed run's inputs.

Polling the REST artifacts endpoint before deploying would not help, because `deploy-pages` reads a different service, and reporters upstream saw the artifact in one and not the other.
Drop the extra attempts once a pinned release retries the lookup itself.

### Seeding already-released versions

`mike` only knows the versions it has deployed, so releases cut **before** this workflow landed aren't in the tree yet, and **the site root has nothing to redirect to until some version claims the default**: the apex domain 404s while every push still reports success.
That was the state from the Q238 cutover until the first seed, because `mike set-default` runs only for a stable tag push or an explicit dispatch, and the last release predated the cutover by four days.
The *Verify the artifact serves a reachable root* step now fails the deploy rather than publishing a 404 silently.

Seed the existing releases once via `workflow_dispatch`, **oldest first, newest last** so `stable` ends on the latest:

| `version` | `docs_ref` | `alias` | `set_default` |
|---|---|---|---|
| `1.0.0` | `v1.0.0` | *(blank)* | `true` |
| `1.1.0` | `v1.1.0` | *(blank)* | `true` |
| `1.2.0` | `v1.2.0` | `stable` | `true` |

Run each from `main`, waiting for one to finish before starting the next (they serialise on the shared `pages-deploy` concurrency group):

```bash
gh workflow run pages.yml --ref main -f version=1.0.0 -f docs_ref=v1.0.0 -f set_default=true
```

`set_default=true` on **every** seed, not just the last, is deliberate.
Each run re-points the root redirect at the version it just deployed, so the root is serviceable from the first seed onward and the final row leaves it on `stable`.
With `set_default` left off, the first two runs would produce a tree with no root redirect at all, which the *Verify the artifact serves a reachable root* step correctly rejects: their content would reach `gh-pages` but never get published.

**Always dispatch from `main`, and always set `docs_ref`.** The two are easy to get backwards:

- *Dispatching from the tag doesn't work.* `workflow_dispatch` reads the workflow file **at the ref you dispatch on**, and a pre-versioning tag's `pages.yml` has neither these inputs nor `mike`.
  The run would reject the inputs, and its flat single-copy deploy would clobber the whole version tree.
- *Omitting `docs_ref` publishes the wrong content.* `mike` builds the **current checkout**, so a seed dispatched from `main` without it would publish feature-ahead `main` as the released docs, reintroducing the "Available now" drift that Q387 and versioning exist to prevent.

`docs_ref` takes a **tag or a branch**.
The workflow fetches it into a private ref first, because `fetch-depth: 0` brings this ref's history and every tag but no other branch, and a branch name alone died with `invalid reference` (every seed before the post-tag pin republish named a tag, so nothing had exercised it).

`docs_ref` restores that ref's `docs/` and `mkdocs.yml` over the working tree.
Four things are deliberately **not** taken from the tag:

| Kept from the current checkout | Why |
|---|---|
| `requirements-docs.txt` | An old pin predates `mike` and version-selector support. |
| `site_url` and `docs/CNAME` | Where the site lives is a property of the site, not of the release. `v1.0.0` predates the custom domain: it has no `docs/CNAME`, and its `site_url` still points at the retired `actions-gateway.github.io/github-actions-gateway/` subpath, which would give that version dead canonical URLs, sitemap, and announce-bar links. |
| `overrides/` | Site chrome, not release documentation. The [announce bar](#the-announce-bar) advertises the newest release site-wide, which is the signal a visitor reading older docs wants. Taking it from the tag pins each version to the highlight prose written the day it was cut. |
| `extra.version` | A pre-versioning tag has no version block, so its pages would render with no selector and strand a visitor on an old release. |
| `hooks` | A tag cut before Q393 does not wire `hooks/release_version.py`, so its announce bar would render the version-free fallback instead of naming the newest release. The whole list is copied, because `INHERIT` replaces a list rather than merging it: a one-entry list left `source_links.py` out, so `1.8.0` and `1.9.0` shipped `.github/` links that 404 (Q1041). |

**A stable tag's deploy takes the same path, since Q1355.** The `handoff` job dispatches on `main` with `docs_ref` set to the tag, so `docs/` and `mkdocs.yml` come from the tag while `overrides/`, `requirements-docs.txt`, `site_url`, `docs/CNAME`, the `hooks:` list and `extra.version` come from `main`.
That is safe for the announce bar's *version*, which the hook derives from the tag list at build time rather than from a string in the checkout; the optional highlight prose is whatever `main` carries when the deploy runs, not what the tag carried.
Refreshing it is an optional pre-flight step in [release.md](../operations/release.md#1-pre-flight).

The `mkdocs.yml` overrides ride in an [`INHERIT`](https://www.mkdocs.org/user-guide/configuration/#inheritance) overlay (`mkdocs.versioned.yml`) rather than a YAML rewrite, so the tag's own nav and config stay byte-for-byte intact: MkDocs deep-merges the inherited mapping, and scalars such as `site_url` are replaced.

A subsequent `main` push adds the `dev` entry.
From then on the workflow maintains everything automatically.

### Local preview of the versioned site

`make docs-serve` previews the **current working tree** only (no selector) — the right tool for writing content.
To preview the full versioned tree with the selector, run `mike` from the docs venv against a local `gh-pages`: `.venv-docs/bin/mike serve`.

## SEO & analytics

Three pieces of machine-readable/operational metadata are wired centrally so they apply site-wide, not per page:

- **JSON-LD structured data** — `overrides/main.html`'s `extrahead` block emits `SoftwareSourceCode` and `Organization` schema on every page, populated from `mkdocs.yml` (`site_name`, `site_description`, `site_url`, `repo_url`).
  Editing those config values updates the structured data automatically; don't hand-paste schema into individual pages.
  Validate built output at [validator.schema.org](https://validator.schema.org/).
- **`robots.txt`** — `docs/robots.txt` lands inside each built version; the `pages.yml` `publish` job writes the **root** `robots.txt` that points crawlers at the default (stable) `sitemap.xml` and `Disallow`s `/dev/` so the unreleased version stays out of the index (avoiding duplicate content across versions).
- **`sitemap.xml`** — generated automatically by MkDocs Material because `site_url` is set; no extra config.
  `robots.txt` points crawlers at it.

### Analytics (Plausible — opt-in)

Privacy-respecting analytics (Plausible: no cookies, no Google Analytics) are wired via config in `mkdocs.yml` under `extra.analytics` and rendered by `overrides/main.html`.
**Disabled by default** — the script is only emitted when `plausible_domain` is non-empty:

```yaml
extra:
  analytics:
    plausible_domain: ""                              # set to enable, e.g. actions-gateway.com
    plausible_src: https://plausible.io/js/script.js  # override for a self-hosted instance
```

To turn analytics on, a maintainer sets `plausible_domain` to the public site domain (this is **not** a secret — it is the same `actions-gateway.com` already in `site_url`) and registers that domain in their Plausible dashboard.
Point `plausible_src` at a self-hosted Plausible to avoid the hosted `plausible.io`.

## Fonts

The site's typefaces are **self-hosted** — no font CDN is contacted.
Material's built-in Google Fonts loader would otherwise fetch Roboto from `fonts.gstatic.com` on every page view, leaking each visitor's IP and User-Agent to Google (the one Google request an otherwise Google-free site would still make).
We disable it and serve our own woff2 instead:

- **`theme.font: false`** in `mkdocs.yml` turns off the loader.
- **`@font-face` declarations + the `--md-text-font` / `--md-code-font` mapping** in `docs/stylesheets/extra.css` point Material at the vendored files.
  Material appends its own system fallback stack, so a face that fails to load degrades to the OS font rather than a serif.
- **woff2 files** live in `docs/assets/fonts/` (latin subset, SIL OFL 1.1).
  See that directory's `README.md` for the file→role table, licensing, and the re-fetch commands.

The pairing is "GitHub-native": **Monaspace Neon** (GitHub's own superfamily) as the display face on the landing hero and each page's `h1`, **IBM Plex Sans** for body copy and headings `h2`–`h6`, and **Monaspace Argon** for code.
To change a face, add its weights to `docs/assets/fonts/`, add matching `@font-face` rules, and update the `--md-*-font` variables (and the `h1` override for the display face).
Keep every face self-hosted — never reintroduce a `theme.font` mapping or an external font `<link>`, which would restore the Google request.

### No flash-of-unstyled-text (FOUT)

Self-hosting alone would still "pop" — the browser only requests a font after parsing CSS, so it paints fallback text, then swaps and reflows once the real face arrives.
Two coordinated pieces stop that:

- **`font-display: optional`** on the text and display faces (`extra.css`).
  Unlike `swap` (zero block period → always paints fallback first), `optional` gives the font a brief window to arrive before first paint and never swaps *late* — so there's no reflow either way.
  The code face (Monaspace Argon) stays `swap`: it's below the fold and we'd rather it always end up in real Monaspace than be dropped to the system monospace on a slow first load.
- **`<link rel="preload">`** for the three above-the-fold faces (Plex Sans Regular
  + Bold and Monaspace Neon Medium) in `overrides/main.html`, using the `| url` filter so the path is correct in both local serve and production, and `crossorigin` because fonts are always fetched in CORS mode.
    This starts the fetch during head parse, so those faces are in memory before first paint.

Net effect (verified in the preview via the Performance API): the preloaded faces finish loading ~30 ms in, well before first contentful paint, so text renders in the correct font on the first frame — no pop.
If you add a weight that appears above the fold, preload it too, or it may briefly render in the fallback.

## The stylesheet (`docs/stylesheets/extra.css`)

Every custom class is namespaced `gag-`, in two families:

- **Components** use BEM — `gag-hero`, `gag-hero__logo`, `gag-hero__phrase`.
  The block name matches the wrapper `<div>` in the Markdown.
- **Utilities** are bare and reusable — `gag-nowrap` (keeps a short code chip on one line inside a narrow table column), `gag-cont`, `gag-asof`.

**Grep the name before adding a class.** A collision does not error — it resolves by specificity, silently.
`.md-typeset .gag-nowrap` (0,2,0) beats a plain `.gag-nowrap` (0,1,0), so a new rule reusing that name has no effect and the symptom is "my CSS does nothing," with nothing in the build to explain it.
A utility that must never change behaviour and a component that must change it at a breakpoint are different classes, even when the declaration is identical.

### Page-scoped table rules

Two pages pin their own table columns, each selected by an element only that page has: `.md-content__inner:has(.gag-vs-hero)` for the why-GAG comparison, and `.md-typeset:has(> h1#api-reference)` for the generated [API reference](../reference/api.md).
Both are there for the same reason.
`auto` table layout splits width by each column's max-content demand, so a column of paragraphs takes width from the columns that carry the row's identity, and the split moves as the container does.
Pin the columns with `table-layout: fixed` rather than tuning the prose.

The comparison table's scope also owns the **last-column accent** (the tinted `td:last-child` and accent-coloured header), and it has to.
"Last column" means GAG on that one table; everywhere else it is whatever the author put rightmost.
The accent was global once, which put it on all ~660 tables in the tree, tinting Validation on the API reference and Fix on the troubleshooting page.
Nothing in the build catches that, because the reveal JS classes every plain table (see [§ Progressive enhancement](#progressive-enhancement-docsjavascriptsextrajs)), so the rule reaches far past the "marketing tables" its comment claimed.
**A new table rule that means something about a specific column belongs in a page scope, not in the global block.**

**The ARC column carries three verdict states, not two.** `gag-yes` and `gag-no` are the verdicts; `gag-unverified` is the muted third, for a claim the project believes and has not checked.
A verdict cell also ends in a `gag-asof` stamp naming the upstream version and the date it was read, which is a content rule rather than a style one and is enforced by `make comparison-stamps-check`.
The reasoning is in [documentation-standards.md](documentation-standards.md#a-competitor-side-verdict-carries-its-own-stamp).
The stamp inherits `--gag-muted` and tabular digits, per the interface rules below; keep it quieter than the claim it sits under, since it is provenance rather than argument.

**What the stamps cost the page, measured on the built site 2026-08-12.** One stamp is 139px on a single line and never wraps, which is what keeps it out of the fixed columns' way: at 1280px the ARC column is 354px and at 375px the whole table is 343px, and neither width introduces horizontal scroll.
It adds ~26px per row, so the table went from roughly 2,010px to 2,453px at 1280px.
The worst ratio is a one-word `yes` row, 53px to 79px, which is also the cell where a bare verdict was least defensible.
Keep a stamp to one line if the format ever grows: a wrapping stamp would pay that cost twice on every row.

### Changing the hero headline

The headline's type size and its two breakpoints are **derived from the longest unbreakable phrase**, not chosen for looks.
The display face is monospace, so a phrase's width is arithmetic: `characters × 0.61em`.
`Self-hosted GitHub Actions` is 26 characters — 15.86em, or 920px at the 2.9rem the headline used to cap at, against a headline column of only 718px.
That is why the cap is 2.2rem, why the logomark stacks above the headline below 56rem instead of eating 162px of the column, and why `gag-hero__phrase`'s `nowrap` releases below 44rem.

Measure before changing any of the three.
Serve the site, then in the browser console read the column against the phrase:

```js
const h = document.querySelector('.gag-hero h1');
h.clientWidth;                                    // column available
h.querySelector('.gag-hero__phrase').getBoundingClientRect().width;  // phrase needed
```

Sweep the viewport widths, not just your own — the binding case is ~1200px, where the logomark hits its 132px size cap while the hero is already at its 44rem max.
Editing the headline **text** is subject to the same arithmetic: a phrase longer than 26 characters needs the cap lowered again, or it will overrun the column.

### Measure the render; the source cannot answer these questions

Every layout defect found in the 2026-08 marketing review was invisible in the Markdown and the CSS, and obvious in one measurement: tile heights, bullet wrapping, separator size, an alignment axis, a `display: flex` that turned prose into non-wrapping flex items, and 24px of horizontal scroll.
**`make check` does not build the site**, so nothing gates any of it.
Run `make docs-serve` and measure.
The `rendered-page-review` skill drives that pass; the probes below are its repo-specific half.

**Sweep the defect class, not the reported instance.** This is the expensive lesson.
One tile was reported as too tall; measuring only that tile missed a duplicated component on a second page, a wall of six admonitions, and two overflow bugs, which then arrived as separate rounds of feedback.
When a visual problem is reported, probe every instance of its class on every page that uses the component.

Four probes cover most of it.
Each returns `[]` or `0` when the page is clean:

```js
// make docs-serve, then at 1440px on the page under review
// 1. bullets that wrap (see the budgets below)
[...document.querySelectorAll('.gag-pillars li li')]
  .filter(b => b.getBoundingClientRect().height /
               parseFloat(getComputedStyle(b).lineHeight) > 1.5)
  .map(b => b.innerText.trim());

// 2. horizontal overflow, and what causes it
document.documentElement.scrollWidth - document.documentElement.clientWidth;

// 3. which element owns the overflow: hide each, watch scrollWidth drop
[...document.querySelector('article').children].map(el => {
  const w0 = document.documentElement.scrollWidth, d = el.style.display;
  el.style.display = 'none';
  const drop = w0 - document.documentElement.scrollWidth;
  el.style.display = d;
  return drop > 0 ? [el.className, drop] : null;
}).filter(Boolean);

// 4. wrap points inside a phrase-wrapped row (each span must report 1)
[...document.querySelectorAll('.gag-claims span')]
  .map(s => { const r = document.createRange(); r.selectNodeContents(s);
              return r.getClientRects().length; });
```

Two cautions learned the hard way.
Measuring a string's width by building a probe span from `getComputedStyle(...).font` under-reported by 40% against the real render; use a `Range` over the actual node instead.
And resizing the *parent* proves nothing about an element sized in `vw` units, which only a real viewport resize will change.

**Probe 2 is the one to run at 320px, not just at 1440px.** A component that fits a laptop can still widen the page on a phone, and the page then scrolls sideways whatever the copy says.
Measured 2026-09-14 across all 63 published pages: clean at 1440px, and two pages over at 320px.
`operations/gitops.md` ran over by 47px and `operations/migration-from-arc.md` by 324px, which rendered a 320px viewport 644px wide.
Both owners were `.persona-pills-top`, the audience pills `docs/javascripts/extra.js` builds from a page's `> **Audience:**` line.

`make render-overflow-check` holds this rule over every published page at 320px and 1440px, in both publication scopes ([testing.md](testing.md#the-render-overflow-gate)).
It is the one gate here that measures the render rather than approximating it from the Markdown, and it asserts only that a page is not wider than its viewport, which needs no budget chosen.

**Audience pills wrap; row pills do not.** `.persona-pill` sets `white-space: nowrap`.
That is right for the row filter chips, whose short persona names read as labels, and wrong for the audience pills above a page title, whose text is whatever that page's `Audience:` line says.
A flex item cannot shrink below its nowrap max-content width, so a long audience phrase widens the page instead of wrapping.
`.persona-pills-top .persona-pill { white-space: normal }` is the whole fix, and it changes nothing at 1440px, where the pills still render on one line.

**A shared component must not carry near-identical content on two pages.** The landing page and `why-gag.md` both ran a `.gag-stats` band whose first and third tiles matched verbatim, number and lead text alike, so the comparison page read as a repeat of the landing page.
The band was removed from `why-gag.md` rather than reworded, because the diagram above it and the table below it already carried that argument.
Only `docs/index.md` and `docs/why-gag.md` use these components, so the check is a diff of two files.

### Card bullets fit on one line

Every bullet inside a `.gag-pillars` card renders on a single line.
The grid is a scanning surface: one wrapped bullet reads as prose among labels, so the copy is written to the column rather than the column widened to the copy.
Two column widths exist, both measured at 1440px with mixed-case prose:

| Grid | Card | Bullet column | Budget |
| --- | --- | --- | --- |
| `.gag-pillars` (three across) | 417px | 347px | **50 characters** |
| `.gag-pillars.gag-cols-2` (two across) | 630px | 559px | **77 characters** |

Count the **rendered** text: link text without its URL, code spans without their backticks.
The budget is a proxy rather than arithmetic, because the body face is proportional: the same column takes 90 narrow characters, 25 wide ones, and 42 inside a code span.
Treat a bullet within a few characters of its budget as unverified.

An expansion that does not fit is the wrong fix, not the bullet's fault.
Prefer the plain term over `Term (ACR)` in a card, and bind the acronym in prose elsewhere on the page, where the layout imposes no budget.
Where no such prose exists, let the linked detail page carry the definition.

`make card-bullets-check` holds the budgets above, measuring the rendered text rather than the source (Q711).
It is a proxy for a proportional face, so it catches a bullet that is over budget in characters and not one that is under budget and wraps on its glyphs.
Verify that second case by rendering.
Reading the Markdown cannot answer it, and neither can counting characters:

```js
// make docs-serve, then on / or /why-gag/
[...document.querySelectorAll('.gag-pillars li li')]
  .filter(b => Math.round(b.getBoundingClientRect().height /
                          parseFloat(getComputedStyle(b).lineHeight)) > 1)
  .map(b => b.innerText.trim());   // must be []
```

Below roughly 1440px the cards narrow and bullets wrap whatever the copy says, so the invariant is defined at full width on a laptop, where the grid is three across.
Only `docs/index.md` and `docs/why-gag.md` use these cards.

### Stat-tile labels are budgeted by the longest one in the row

`.gag-stats` is a four-across grid of height-equalised tiles, so **the longest label sets the height of every tile in the row** and the short ones pay for it in whitespace.
This is the failure the tile author never sees: their own tile looks fine, and the damage lands on their neighbours.

Measured at 1440px, where each tile is ~306px wide:

| | Longest label | Row height | Worst dead space |
| --- | --- | --- | --- |
| Healthy (`index.md`) | 120 chars | 189px | 45px, one line |
| Broken (removed from `why-gag.md`, 2026-08-07) | 302 chars | 298px | ~200px |

Keep every label in the row within roughly **86 to 120 characters** and within about 35 characters of each other.
A label that needs more than that is making an argument, and an argument belongs in prose or a table rather than in a tile whose whole job is to be glanced at.

```js
// make docs-serve, then on /
const t = [...document.querySelectorAll('.gag-stat')];
const h = Math.max(...t.map(x => x.getBoundingClientRect().height));
t.map(x => [x.querySelector('.gag-stat__num').innerText,
            x.querySelector('.gag-stat__label').innerText.trim().length,
            Math.round(h - x.querySelector('.gag-stat__label').getBoundingClientRect().bottom
                         + x.getBoundingClientRect().top)]);
// third column is dead space in px; a large spread means the row is unbalanced
```

**Two pages must not carry near-identical bands.** `index.md` and `why-gag.md` both used one, and two of the four tiles matched verbatim, number and lead text alike, so the comparison page read as a repeat of the landing page.
The band was removed from `why-gag.md` rather than reworded: the outcome flow diagram above it and the capability table below it already carried the same argument twice.

### The light palette

Light mode does not use Material's `primary: black` chrome.
A black header, tab bar and footer around a pure-white page put the two highest-contrast edges on the screen at its frame, so the page read as harsher than dark mode.
The light block in `extra.css` instead sets an off-white canvas (`#f6f8fa`), white cards and code blocks on it (`--gag-surface`), a white header and tab bar with a hairline rule, a pale footer, and an accent-tinted announce bar whose `<code>` version strings take a tint of the bar's own ink.
Code uses GitHub-light syntax colours in place of Material's saturated defaults.

`primary: black` paints the header, tab bar, drawer title and mobile repo link with direct `background-color` rules, not only through `--md-primary-fg-color`, so each one is overridden by name.
The search field's tint lives on `.md-search__form`, not the input.

Moving the canvas off white cost contrast, so the inks were re-measured on it (2026-10-26): `--gag-muted` darkened from `#6e6e6e` to `#646464` to stay at Lc 75, and the footer's secondary inks rose to 0.88 and 0.8 alpha to clear 75 on the footer strip.
The badges dropped to Lc 64.9–67.2, still inside the spot-text band below.
Slate is untouched apart from the announce-bar chips.

### Interface rules the custom layer must satisfy

Material owns the page chrome and handles its own controls.
The `gag-`, `persona-` and `backlog-` components are hand-built on top of it, so nothing checks their hit targets, contrast, or animation properties but this page.
Each rule below was measured against the render on 2026-08-08, and each has a probe because none of them can be answered by reading the source.

| Rule | Applies to | How it is checked |
| --- | --- | --- |
| A control clears 24px on both axes | every hand-built button, chip and pill | `getBoundingClientRect()`; a link inside running prose is exempt, since the paragraph is the target |
| Text takes `--gag-muted` / `--gag-accent-ink`, never a raw Material token | any custom rule setting `color` | the sweep below, **run in both palettes** |
| Figures carry tabular digits | numbers a reader compares in a row, or watches change | `font-variant-numeric`, plus a width check across differing digits |
| A transition names its properties, and only compositor ones | every custom `transition` | the duration-gated audit below |
| No component widens the page past the viewport | every hand-built component, checked at 320px | `documentElement.scrollWidth - clientWidth`, then hide each `article` child to find the owner (probe 2 above) |

**Check the dark palette separately, and expect it to be the worse one.** Material's muted-text token is near-symmetric in alpha and not in perceived contrast: `--md-default-fg-color--light` is `rgba(0, 0, 0, 0.54)` over white, which composites to `#757575` for `Lc 72`, and `rgba(226, 228, 233, 0.56)` over slate's `#1e2129`, which composites to `#8c8e95` for `Lc 39.4`.
A component inheriting it loses 32.6 points when the reader flips the palette, with nothing in the source to show it.

That is why secondary text and accent labels take `--gag-muted` and `--gag-accent-ink` rather than the Material tokens, on the same ink/fill split as `--gag-win-ink`.
**Use them for any custom rule setting `color`**; a new rule reaching for `--md-default-fg-color--light` reintroduces the asymmetry silently.

| | Light | Dark |
| --- | --- | --- |
| `--gag-muted` | `#646464`, Lc 75.3 on the canvas, 79.6 on a card | `hsl(225 15% 70%)`, Lc 55.6 |
| `--gag-accent-ink` | `#2456c9`, Lc 77.1 on the canvas | `hsl(220 82% 78%)`, Lc 61.5 |

**The dark values are capped, not chosen.** Slate's own body text is only `Lc 66.9`, so muted prose that reached 75 would out-contrast the body copy it is meant to sit beneath.
55.6 and 61.5 are the most those tokens can carry while the hierarchy holds; raising the ceiling means raising Material's palette, which is Q734.
Dark therefore still reads below the body-text floor, by design and on the record.

Two things the rule does **not** cover.
A short badge label (the five [marketing badges](#marketing-badges), measured Lc 64.2 to 71.1 on their own chip backgrounds) is spot text a reader recognises rather than reads, so the body-text floor is the wrong bar for it.
And an icon carries the non-text bar, not this one.

**A new badge is measured into that band, not chosen to look like it.** The three added in 2026-08 (`.gag-release-chip` 69.4/64.6, `.gag-new-badge` 70.3/64.2, `.gag-tier-badge` 70.9/64.3, light/dark) were computed by compositing each chip's `rgba` fill over the page background and running the APCA formula below over the pair: the same arithmetic the in-page probe does, which is why the reimplementation was first checked against every published anchor on this page (106, 63.1, 0, 75.2, 81.4, 39.4) before any of its verdicts were believed.
The tier badge's first dark ink landed at 57.8 and was lightened until it cleared the band; nothing about the source said so.

**Known residue, so the sweep is not read as a pass/fail gate.** APCA asks `Lc` 90 of 16px regular-weight prose, and muted text that reached 90 on white would be `#4a4a4a`: no longer muted, and no longer distinguishable from body copy.
The tokens above deliberately stop short.
What that leaves, measured on `/why-gag/`:

| Palette | Below the strict floor | Bounded by |
| --- | --- | --- |
| Light | `.gag-flow__sub` (Lc 79.6 against 90), `.gag-flow__arrow` (75.3), `.gag-vs-row__text` (85.6 against 90) | the size of the type, not the token: at 15.6px regular nothing short of near-body ink clears 90 |
| Dark | ten selectors, Lc 55.6 to 69.3 | Q734: slate's body copy is itself Lc 66.9, so `.gag-flow__title` and `.gag-vs-row__text` sit at the palette ceiling rather than at a token we chose |

Treat the sweep as a **comparison against these numbers**, not as a list that must be empty.
A new entry, or an existing one that drops, is the finding.

`getComputedStyle` returns the token unresolved, so the alpha has to be composited against the real ancestor background before it means anything:

```js
// make docs-serve, then on any page. Returns [] when the page is clean.
const apca = (t, b) => {                       // APCA 0.98G-4g
  const Y = c => { const f = v => (v / 255) ** 2.4;
    return 0.2126729 * f(c[0]) + 0.7151522 * f(c[1]) + 0.0721750 * f(c[2]); };
  let Yt = Y(t), Yb = Y(b);
  if (Yt < 0.022) Yt += (0.022 - Yt) ** 1.414;
  if (Yb < 0.022) Yb += (0.022 - Yb) ** 1.414;
  if (Math.abs(Yb - Yt) < 0.0005) return 0;
  const [S, off] = Yb > Yt
    ? [(Yb ** 0.56 - Yt ** 0.57) * 1.14, -0.027]
    : [(Yb ** 0.65 - Yt ** 0.62) * 1.14, 0.027];
  return Math.abs(S) < 0.1 ? 0 : Math.round(Math.abs(S + off) * 1000) / 10;
};
const rgb = s => { const m = s.match(/[\d.]+/g);
  return m && m.slice(0, 3).map(Number).concat(m[3] === undefined ? 1 : +m[3]); };
const over = (f, b) => f.slice(0, 3).map((c, i) => Math.round(c * f[3] + b[i] * (1 - f[3])));
const bgOf = el => { const st = []; let e = el;
  while (e && e !== document.documentElement) {
    const c = rgb(getComputedStyle(e).backgroundColor);
    if (c && c[3] > 0) { st.push(c); if (c[3] === 1) break; }
    e = e.parentElement; }
  let base = rgb(getComputedStyle(document.body).backgroundColor).slice(0, 3);
  for (let i = st.length - 1; i >= 0; i--) base = over(st[i], base);
  return base; };

["default", "slate"].flatMap(scheme => {
  document.body.setAttribute("data-md-color-scheme", scheme);
  return [...document.querySelectorAll('[class*="gag-"], [class*="persona-"]')]
    .filter(el => el.getClientRects().length && el.textContent.trim())
    .map(el => { const cs = getComputedStyle(el), bg = bgOf(el), fg = rgb(cs.color);
      const px = parseFloat(cs.fontSize);
      return { scheme, cls: el.className, px, Lc: apca(fg[3] < 1 ? over(fg, bg) : fg, bg),
               need: px >= 24 ? 60 : px >= 18 || +cs.fontWeight >= 700 ? 75 : 90 }; })
    .filter(r => r.Lc < r.need);
});
```

Sanity-check any reimplementation against the published anchors before trusting a verdict: black on white is `Lc 106`, `#888` on white is `Lc 63.1`, and white on white is `0`.

The animation rule needs its own gate, because `transitionProperty` computes to `all` on **every** element that has no transition at all.
Reading it directly reports the entire DOM as a violation, which is indistinguishable from a real finding until you notice the count:

```js
[...document.querySelectorAll('[class*="gag-"], [class*="persona-"]')].flatMap(el => {
  const cs = getComputedStyle(el);
  const durs = cs.transitionDuration.split(",").map(parseFloat);
  if (!durs.some(d => d > 0)) return [];                       // no real transition
  return cs.transitionProperty.split(",").map(s => s.trim())
    .filter((p, i) => durs[i % durs.length] > 0 &&
      (p === "all" || /^(top|left|right|bottom|width|height|margin|padding|inset)/.test(p)))
    .map(p => el.className + " → " + p);
});                                                            // must be []
```

**`rem` is 20px here, not 16px.** Material sets the root to 125%, so a source read of `font-size: 0.95rem` on the calculator inputs suggests 15.2px and a mobile Safari zoom-on-focus, and the render is 19px with no zoom.
Convert against 20px, or measure, before filing a size finding.

## Local preview

```sh
make docs-serve   # live-reload preview at http://localhost:8000/
make docs-build   # strict build of both scopes into site/ and site-dev/
make docs-export  # offline copy of the release scope, plus a zip, in site-export/
```

Both targets provision an **isolated venv** (`.venv-docs/`, gitignored) from the pinned `requirements-docs.txt` and reuse it across runs, so the docs toolchain never touches the host Python — `python3` is the only host prerequisite (`scripts/ci/check-tools.sh`, extended tier).
On Debian/Ubuntu the stdlib venv module ships separately: `apt-get install python3-venv` if `python3 -m venv` fails.

The toolchain is pinned **exactly** — MkDocs 2.0 is incompatible with Material 9.x, so don't float the versions in `requirements-docs.txt`.

**`make check` does not run `make docs-build`.** The fast gate covers `doc-links`, which resolves links and anchors against the Markdown; MkDocs' own strict validation runs in CI (`pages.yml`) and locally only when you invoke it.
A change that alters rendering is therefore not verified by a green `make check` alone.
Run `make docs-build` too, and for the card grids or a wide table, serve the site and look.

### Offline export

`make docs-export` builds the release scope into `site-export/actions-gateway-site/` and zips it to `site-export/actions-gateway-site.zip`, for reading the site with no server and no network.
Unzip it and open `index.html`.

It builds from `mkdocs-offline.yml`, which inherits `mkdocs.yml` and adds Material's `offline` plugin.
That plugin rewrites every link to a relative `.html` path and inlines the search index, so navigation and search work from disk; fonts, CSS, and JavaScript are already self-hosted.

**A link written as raw HTML is the one exception.** MkDocs never resolves it, so it keeps the live site's directory form (`../operations/foo/`), which opens a folder listing from disk.
`hooks/offline_links.py` rewrites those to the page's `.html` file, and only when directory URLs are off, so the live site is untouched.
After building, the target checks that every local `href` and `src` in the export names a file on disk and fails if one does not, listing the page and the link; `mkdocs --strict` cannot see these.
Three things still need the live site: the version selector (it reads mike's `versions.json`), the outbound GitHub links, and the announce bar, which is frozen at the newest tag in your checkout.

## The two link gates

`docs/` is rendered by two engines with different link semantics, so **one gate cannot cover both** (Q560):

| Gate | Oracle | Runs in |
|---|---|---|
| `make doc-links` (`scripts/docs/check-doc-links.sh`) | github.com — GitHub's heading slugger, directory listings | `doc-links.yml`, `make check` |
| `make docs-build` (`mkdocs build --strict`) | the published site — Python-Markdown slugs, MkDocs path resolution | `pages.yml`'s PR `build` job |

The first gate reads the MkDocs dialect even though it answers for GitHub: its parser handles `!!!` admonition bodies and `markdown="1"` HTML, so a link inside one is checked rather than silently skipped as an indented code block (Q612).

Two engines, two gates.
`docs/releases/` is the exception that needs a third: those files publish to neither, and their links are all absolute into the versioned site, so `make release-links-check` resolves them against a local `site/` build ([testing.md § The release-link gate](testing.md#the-release-link-gate)).

A link can pass one and 404 on the other.
Three divergences have actually shipped broken:

- **Duplicate headings.** Both engines de-duplicate repeated heading slugs, with different suffixes: GitHub writes `#rollback-1`, Python-Markdown writes `#rollback_1`.
  Neither suffix is configurable, so **make the headings unique** rather than linking a generated suffix — four `### Rollback` sections became `### GMC rollback`, `### AGC rollback`, and so on.
  A duplicate heading is also how a repo-local TOC silently lies: two entries resolve to the same anchor and both gates pass.
- **Bare `dir/` targets.** GitHub renders `[x](examples/policies/)` as that directory's `README.md`; MkDocs has no directory to serve, leaves the link alone, and it resolves under the *page* URL.
  Link the `README.md` explicitly — MkDocs maps it to the section index, so both renderings work.
- **Angle brackets in a heading.** Python-Markdown strips `<field>` as an HTML tag before slugging; GitHub keeps the word and drops only the brackets.
  Spell placeholders without `<>`.

Only the PR gate is strict.
The deploy job builds a tag's own docs, and a release cut before this gate existed must stay publishable.

`mkdocs.yml`'s `validation` block is what makes this fail at all: MkDocs reports these as INFO by default, invisible under a green build.
The same block raises `nav.omitted_files` for the nav-coverage gate ([§ What belongs in `nav`](#what-belongs-in-nav)); `absolute_links` and `nav.not_found` keep their defaults deliberately, the latter because it already defaults to `warn`.

Neither gate covers a link to a page the build's own scope excludes — MkDocs clamps that one below warning level whatever `validation` says.
That is [`hooks/source_links.py`](../../hooks/source_links.py)'s job instead; see [§ Unpublished is per build, not per path](#unpublished-is-per-build-not-per-path-q561).

### The backlog renders at build time

`/dev/queue/` is the item store's `README.md` with the ordered backlog appended by `hooks/queue_page.py`, which shells out to `queue.py render` and inserts its table.

Nothing is generated into the tree, which is the point.
An earlier sketch wrote `docs/queue/index.md` at build time and needed a `.gitignore` entry plus a gate to stop a stale committed copy reappearing; appending to a page MkDocs already serves needs neither, because there is no artifact to commit.
On github.com the same README renders as the conventions alone, which is the right reading there: a reader browsing the source does not want 177 rows.

**The table comes from `queue.py render`, not from a second renderer**, so the page and the CLI cannot disagree about order, truncation or status.

Three things this wiring depends on, all of which fail quietly:

- **`queue_page.py` must precede `source_links.py` in `mkdocs.yml`.** Hooks run in listed order and both use `on_page_markdown`; an item's `target` routinely points outside `docs/` (a Go file, a workflow), which is exactly what `source_links` absolutizes.
  Appended after it, those links reach the build unrewritten: 56 `--strict` warnings, all of them the same shape.
- **The guard counts item rows, not bytes.** `render` against an absent or empty store exits 0 and prints the two header lines, so a non-empty-output check reads 67 characters of table furniture as a healthy render.
  Measured: pointing the hook at a missing directory built green until the guard counted rows, which is the empty backlog publishing as a current one.
- **A row's link may leave `docs/`, but it must not come back.** MkDocs resolves a `docs/queue/` page's links from `queue/` inside `docs/`, so `../../scripts/go/coverage.sh` is fine: it stays out, and `source_links` rewrites it to a `repo_url` blob URL.
  `../../docs/development/go-workspaces.md` escapes and re-enters, which `source_links` reads as a published page and leaves alone, so `--strict` aborts; a link leaving the repository altogether is dead the same way, since no URL can be built for it either.
  `make queue-rules-check` rule 14 catches that shape without building the site, because nothing in `make check` or `make docs-gates` does (Q1054).
  Write it relative to the store: `../development/go-workspaces.md`.

## A pipe inside a table cell's code

A pipe in a table cell is written `\|`, and the two engines disagree about it inside a code span.
GitHub unescapes it everywhere in the row, so `` `agc\|proxy` `` shows `agc|proxy`; Python-Markdown leaves it alone inside code, so the site showed `agc\|proxy` and a PromQL query pasted from it matched a literal pipe (Q1269).
A bare `|` is no fix: it renders here and splits the cell on GitHub.

So the source keeps GitHub's form, and [`hooks/table_pipes.py`](../../hooks/table_pipes.py) makes the site agree with it.
It rewrites `\|` to `|` inside code spans on table rows before Python-Markdown reads the page, then warns on any table cell whose `<code>` still renders `\|`, which fails the `--strict` build.
It is the last hook in `mkdocs.yml` so the backlog table `queue_page.py` appends gets the same treatment, since `queue.py render` escapes every pipe in a note.
A cell that genuinely means a backslash-pipe writes it as `<code>\&#124;</code>`, which the check does not read as one.

The check catches a `\|` the rewrite missed, not one it removed wrongly.
The rewrite treats any line opening with `|` as a row, so a table-shaped line in an indented code block or a list item's continuation would lose a `\|` that GitHub keeps; no page holds one.
`check-webhook-selectors.py`, the one Markdown checker that reads a cell's text, already reads `\|` as `|`, so it and the site agree.
Unit tests: `scripts/docs/table-pipes-hook-test.sh`, under `make check`.

## Publication scope

Scope is **per version**, not per site (Q558):

| Version | Publishes |
|---|---|
| `stable` and every numbered release | Operator docs only: `docs/design/`, `docs/operations/`, `docs/index.md`, `why-gag.md`, `features.md`, `roadmap.md` |
| `dev` | The above **plus** the repo-internal docs: `docs/queue/` (the [backlog](#the-backlog-page), rendered [at build time](#the-backlog-renders-at-build-time)), `docs/plan/`, `docs/development/` (this file included), `docs/assets/`'s READMEs |
| *no version* | `docs/releases/` — see the trap below |

A release is a frozen build, so a backlog published in one would be a snapshot stale from tag day.
`dev` redeploys on every push to `main`, which is the only place a live backlog is honest.

One env var carries the difference.
`mkdocs.yml`'s `exclude_docs` is an [`!ENV` tag](https://www.mkdocs.org/user-guide/configuration/#environment-variables) whose **default** is the full repo-internal exclusion list; the `dev` deploy step in `pages.yml` overrides `MKDOCS_EXCLUDE_DOCS` with a shorter one.
Release deploys never set it, so no release version — existing or future — can gain a repo-internal page.

Two traps worth keeping in mind when editing that wiring:

- **Unset and empty mean opposite things.** The `!ENV` default applies only when the variable is *absent*.
  `pages.yml` therefore `export`s it inside a conditional rather than using a step-level `env:` with a `${{ … && … || '' }}` expression, which would set it to `''` on every release and publish the internal docs everywhere.
- **`docs/README.md` stays excluded on every version**, including `dev`.
  MkDocs drops it anyway as a conflict with the `index.md` landing page; leaving it in the list keeps that from surfacing as a build warning.
  Because it is never a site page, a doc that links to it must use the absolute `github.com` URL — a relative `../README.md` fails `mkdocs build --strict`.
- **`docs/releases/` is excluded on every version too**, and it is the one entry that is not a repo-internal-vs-operator split: those files are GitHub Release bodies, authored for github.com's comment-flavour renderer.
  Their GFM alerts (`> [!WARNING]`) have no MkDocs equivalent and would publish as literal text, and their links already point into the versioned site.
  The exclusion is spelled out in **four** places that must agree — `mkdocs.yml`'s default, the two `env:` blocks and the one `export` in `pages.yml`, and `scripts/docs/docs-preview.sh`.
  Miss the last and `make docs-build` disagrees with CI.

PR builds validate **both** scopes (`pages.yml`'s `build` job runs `mkdocs build` twice), so a PR that breaks a plan or development page fails there rather than on `main`.
`make docs-build` does the same locally — see [§ The two link gates](#the-two-link-gates).

A push to `main` re-runs that gate (`pages.yml`'s `validate` job), because a PR gate only ever sees its own base.
Two PRs open at once can each pass and still merge into a red `main` — Q560 raised the link validation to warnings while Q558 added a link that trips it, and the breakage surfaced two hours later on an unrelated docs PR (Q562).
`validate` runs beside the deploy rather than gating it: the point is a red status on `main`, not a stalled `dev` version.

### What belongs in `nav`

The `nav` is the operator-facing table of contents, so a published page is either in it or declared in `not_in_nav`.
Two kinds are declared:

- the repo-internal tree the `dev` version publishes (`queue/`, `plan/`, `development/`), reachable by URL, by search, and from the roadmap's backlog link;
- `operations/examples/`, sample manifests reached from the page that explains them ([admission-policies.md](../operations/admission-policies.md)) rather than browsed from the TOC.

Everything else in `nav`.
That makes MkDocs' "pages exist in the docs directory, but are not included in the `nav` configuration" list the accidental omissions only, and **the list must be empty** — an entry is a page a reader can now reach only by search or URL.
Q562 was three such pages (the admission-policy matrix, Appendix H, the protocol-dependency register) sitting unnoticed in it.

**That is a gate, not a habit** (Q563).
MkDocs reports the list at INFO, which never fails a build, so `mkdocs.yml` raises `validation.nav.omitted_files` to `warn` and `--strict` turns it into an error — the same INFO-to-warning move [§ The two link gates](#the-two-link-gates) makes for links.
Add a page and `make docs-build` fails until it is either in `nav` or declared in `not_in_nav`:

```
The following pages exist in the docs directory, but are not included in the "nav" configuration:
  - operations/your-new-page.md
Aborted with 1 warnings in strict mode!
```

Both scopes are checked, because nav coverage is decided per build: a `development/` page is a page only on `dev`, so the release-scope build cannot see it.
`not_in_nav` is what suppresses the report for a deliberate omission, so it stays populated — the empty list is MkDocs' *reported* one, never this key.
The one inert entry is `/README.md`: MkDocs drops `docs/README.md` as an `index.md` conflict before nav is evaluated, so it reaches no scope's list and is kept only to mirror `exclude_docs`.

### The backlog page

The backlog renders at [`/dev/queue/`](https://actions-gateway.com/dev/queue/) with filter chips over its table — see [§ Progressive enhancement](#progressive-enhancement-docsjavascriptsextrajs).
The store stays the single source of truth: `queue.py lint`, the [store rules](maintaining-backlog.md), and every item's own page operate on `docs/queue/`, and the rendered index is a read-only view of it.
It replaced `/dev/STATUS/`, which the retired table published, and the chips carried across unchanged because `queue.py render` emits the same headers, backticked labels and emoji status the table carried.

**How a reader reaches it.** The page is deliberately absent from the `nav` (see [§ Publication scope](#publication-scope)), so three routes carry the traffic:

| Route | Reaches it from |
|---|---|
| The **version banner** (below) | any page of a non-default version — the only site-chrome entry point |
| [`roadmap.md`](../roadmap.md) | the intro paragraph and § How priorities are set, on **every** version (the URL is version-pinned, so it stays honest from `stable`, where the page does not exist) |
| [`docs/README.md`](https://github.com/actions-gateway/github-actions-gateway/blob/main/docs/README.md) | github.com, where contributors start |

Site search finds it too, but only *within* the `dev` version — Material's search index is per-version, so a search run from `stable` will never surface it.

**Accepted wart:** mike's version switcher keeps the current path, so switching from the backlog page to `stable` lands on a 404.
That is inherent to any per-version page.

### The version banner

The yellow bar reading *"You're not viewing the latest release"* is the `outdated` block in [`overrides/main.html`](../../overrides/main.html).
Material renders that bar **only when a theme override fills the block** — the stock one is empty — so before this existed no version carried the not-canonical framing at all, `dev` included, despite `extra.version.default: stable` being set.
Do not assume the version selector implies a banner; it does not.

`stable` is the default, so every other version shows it: the unreleased `dev` docs and any older release.
The backlog link inside it is gated on `config.extra.backlog_page`, which [`hooks/backlog_link.py`](../../hooks/backlog_link.py) derives from the build's own file set rather than from a second flag that could drift out of step with `exclude_docs` — the link renders exactly where the page exists.
An older release therefore gets the warning without a link that would 404.

Two traps if you edit that block:

- **`exclude_docs` does not remove a file.** MkDocs keeps it and marks it `InclusionLevel.EXCLUDED`, so presence in `files` proves nothing — the hook has to read `file.inclusion.is_included()`.
  Testing only the former puts the link on every release.
- **`404.html` renders this block with no `page` in context.** Anything reading `page.url` there fails the whole build (and hand-building `{{ base_url }}/…` yields a protocol-relative `//STATUS/`).
  Hence the absolute `site_url` for the release link and the `| url` filter for the per-page one.

## Links into the source tree

`docs/` doubles as in-repo documentation browsed on github.com, where a relative link like `../cmd/agc/main.go` resolves to the source file.
MkDocs has no such file to serve, so it leaves the link alone and the published page 404s.
[`hooks/source_links.py`](../../hooks/source_links.py) rewrites every relative target **this build does not publish** into an absolute URL under `repo_url`, so one markdown link works in both places:

| Written in markdown | Published as |
|---|---|
| `../cmd/agc/main.go` | `{repo_url}/blob/{ref}/cmd/agc/main.go` |
| `../cmd/agc/main.go:91` | `{repo_url}/blob/{ref}/cmd/agc/main.go#L91` |
| `../cmd/gmc/internal/` | `{repo_url}/tree/{ref}/cmd/gmc/internal` |

`{ref}` is `$GAG_DOCS_SOURCE_REF`, defaulting to `main`; `pages.yml` sets it to the tag when deploying a release, so each version links to the source it documents.
A target that **doesn't exist in the working tree is left alone** — a typo should keep failing MkDocs' link check rather than become a plausible-looking 404.
So is a **directory under `docs/`**, which resolves to that directory's page rather than to the tree ([§ The two link gates](#the-two-link-gates) owns that case).

Both link syntaxes are rewritten — inline `](target)` and the reference-style
`[label]: target` definition. Python-Markdown resolves the two into the same
link, so covering only the first would leave the rarer form silently dead.

This was already needed before the backlog page: `design/` and `operations/` shipped such links dead.
Publishing the repo-internal docs made it load-bearing — 724 links across the tree, dozens in the backlog alone.
`scripts/docs/source-links-hook-test.sh` asserts the rewrite in both directions under `make check`.

### Unpublished is per build, not per path (Q561)

"Does not publish" is decided **per build, from its own file set** — `on_files` records the src_uris whose `inclusion.is_included()`, the same derivation [`hooks/backlog_link.py`](../../hooks/backlog_link.py) uses for the banner link.
Escaping `docs/` is only one way to qualify.
The other is [publication scope](#publication-scope): `plan/`, `development/` and `queue/` are pages on `dev` and absent from every release, so a `design/` page citing `../plan/archive/milestone-4.md` must resolve **in-site on `dev`** and **on github.com from a release**.
One markdown source, both renderings, no per-version editing:

| Scope | `../plan/archive/milestone-4.md` becomes |
|---|---|
| `dev` | `../../plan/milestone-4/` — the published page |
| `stable`, every release | `{repo_url}/blob/{ref}/docs/plan/archive/milestone-4.md` |

Fragments ride along verbatim (`#12-live-multi-tenant-validation-evidence…`), which is why the two gates still get the last word on anchors: `make doc-links` already validates them with GitHub's slugger, and GitHub's blob view is exactly where a release now sends the reader.

**Why this can't be a gate instead.** MkDocs reports a link to an excluded page as `Doc file 'X' contains a link to 'Y' which is excluded from the built site` — and clamps it with `min(logging.INFO, validation.links.not_found)`, so **no `validation` setting can raise it to a warning** and `--strict` will never fail on one.
It also still emits the relative URL, so the page ships a live-looking link that 404s.
Before this rewrite existed that was 120 links across 22 operator pages on every numbered version.
Handling it in the hook, per build, is what makes the class of bug unreachable rather than merely fixed: there is no link left to write incorrectly.

**`docs/README.md` is unpublished on every version, `dev` included** — MkDocs drops it outright where an `index.md` shares the directory, so it never reaches `files` at all (`exclude_docs` listing it only keeps that from surfacing as a build warning).
The hook absolutizes it to github.com, which is where that link means to go anyway.

## Brand assets

The logomark and icon set are **generated, not hand-edited**.
Edit `docs/assets/generate-logomark.py` (the parametric faceted-ring mark) and re-render the rasters with resvg — full procedure in [`docs/assets/README.md`](../assets/README.md).
The same README also covers the animated wormhole logomark (`generate-wormhole-animation.py` + `render-wormhole-animation.sh`); the light looping WebP is committed (README footer + 404 page) and the full-fidelity MP4 is generated on demand into the gitignored `tmp/`.

## Progressive enhancement (`docs/javascripts/extra.js`)

The interactive features layer on top of plain markdown that already renders on github.com, so they must degrade to readable content without JS:

| Feature | Source markdown it enhances |
|---|---|
| Persona filter chips + per-row pills (clicking a row pill selects its chip) | the `Personas` column of the table in `docs/operations/README.md` |
| Per-doc audience pills | the `> **Audience:** …` blockquote under each operations doc's title |
| Reading-path role chips | the bold role leads (`**Architect**`, …) in `docs/design/README.md` § Reading Paths by Role |
| Backlog label / status / size chips + per-row label clicks | the `Labels`, `St` and `Sz` columns of the backlog table rendered at `/dev/queue/` |
| Scroll reveals | landing + `why-gag` pages only (skipped for `prefers-reduced-motion` / no-JS) |

**Keep those source markers intact** when editing — deleting the table column, a blockquote, or a bold role lead silently breaks the matching site feature.

### Chip selection lives in the query string

Every chip bar owns a query key, so a filtered view is a link a reader can copy: `persona` on the operations index, `role` on the design index, and `label`, `status` and `size` on the backlog.
Selecting the default (`All`) drops the key rather than writing it, keeping an unfiltered URL clean.

Two properties are load-bearing, and both are easy to break by accident:

- **`replaceState`, never `pushState`.** Filtering is not navigation.
  Pushing would make the back button walk every chip the reader tried.
- **A click and a reload must produce the same page.** The backlog renders one bar per dimension *per table*, and all four tables share the `label` key, so restoring `?label=ci` filters all four.
  A click therefore applies to every bar owning that key, not just the one clicked.
  A bar whose table has no such chip falls back to `All` rather than emptying itself, which is also what makes an unrecognised value in a hand-edited URL harmless.

Verify both paths agree, rather than either one alone:

```js
// make docs-serve with the dev scope, then on /queue/
const counts = () => [...document.querySelectorAll('.backlog-count')].map(c => c.textContent);
// click path
document.querySelector('.backlog-filter .persona-chip[data-persona="ci"]').click();
JSON.stringify(counts());        // compare against a reload of the URL it just wrote
```

The backlog page is `dev`-scope only, so the default `make docs-serve` serves a 404 for it.
Preview it with the dev exclusion list:

```bash
MKDOCS_EXCLUDE_DOCS=$'/README.md\n/releases/\n' PORT=8043 make docs-serve
```

The backlog chips read the **rendered cells**, so they follow the backlog format rather than duplicating it: labels are the backticked values in the `Labels` column (each renders as its own `<code>`), status comes from the `St` emoji (🔲 → Ready, 🚫 → Blocked; the Progress table's ✅/⚠️ → Done/Open), and size from `Sz`.
Adding a label to the [legend](maintaining-backlog.md) needs no site change — a new value simply gets its own chip.
The tables are matched **by shape**: a `Labels` column *and* an `ID`/`Item` first column.
Both halves matter — the metric tables in `design/02-architecture.md` and `operations/observability-metrics.md` also head a column `Labels`, and the first-column test is what keeps chips off them.

A dimension every row shares is dropped rather than rendered, since selecting it could only ever show the whole table: the Progress table's `Status` column is all ✅ today, so it gets no Status bar — and grows one automatically the moment a plan goes ⚠️.
The same rule means Deferred and Flake watch, which have no `St` column at all, show only Label and Size.

## Persona / audience tags live in two places

A doc's audience is recorded twice, by design:

1. the operations index `Personas` column (`docs/operations/README.md`) — drives the filter chips, and
2. that doc's own `> **Audience:** …` blockquote — drives the per-doc pill.

When you retag a doc, **update both**; they should agree.
The blockquote is a comma-separated list of those tags and never a sentence: the pills split it on commas, so a sentence's own commas cut it into fragment chips, and any qualifier belongs in the page's opening paragraph instead.
There is no CI check — it's two lines kept in sync by hand (deliberately not worth automating).

The per-doc pills also **deep-link** to `operations/?persona=<persona>`, and the index reads that query param on load to pre-apply the matching chip.
The href starts from the site root, read from the `base` field of the `__config` JSON Material writes into every page, so a pill works on a page at any depth, `reference/` included; on a page served as `*.html`, as in the offline export, it names `operations/index.html` because no directory index is served there.
The link is generated from the blockquote, so keeping (1) and (2) in agreement is enough — just don't rename a persona in only one place.
