# Keeping pinned dependencies current

Everything this repo builds on is pinned for reproducibility — Go modules, Docker base images, GitHub Actions, and a handful of tool versions.
Pinning trades automatic freshness for determinism, so each pinned surface needs a channel that bumps it on a schedule.
This doc is the map of those channels: what is automated, by what, and where the manual edges are.
`make pin-updaters-check` holds a pin to it: see [Adding a pin](#adding-a-pin).

## What updates each surface

| Surface | Where it's pinned | Update channel |
|---|---|---|
| Go module deps | `*/go.mod`, vendored in `vendor/`, `tools/vendor/` and `devtools/vendor/` | **Dependabot** (`gomod`, weekly: one group across the workspace modules, so a shared bump opens one PR rather than one per module, and one each for `tools/` and `devtools/`, which [need a workaround](go-workspaces.md#why-toolsgomod-carries-a-placeholder-replace)) → auto-repaired by [`dependabot-go-sync.yml`](../../.github/workflows/dependabot-go-sync.yml), and auto-rebased when stale by [`dependabot-rebase-stale.yml`](../../.github/workflows/dependabot-rebase-stale.yml) |
| GitHub Actions (`uses:` SHAs) | `.github/workflows/*.yml` | **Dependabot** (`github-actions`, weekly, grouped) |
| Docker base images (`FROM` digests) | `Dockerfile` (all image stages), `scripts/dogfood/*/Dockerfile` | **Dependabot** (`docker`, weekly, grouped) |
| Manifest images under `deploy/` | `image:` in the registry mirror, Dragonfly, Athens, actions cache, Kata runner pod, monitoring preview and dind template manifests | **Dependabot** (`docker`, weekly, one group for the dind daemon and one for the rest). It moves a `tag@sha256` pin's tag and digest together. It reads only the directories the entry lists, not their subdirectories or a kustomization's `resources:`, so a new manifest directory needs its own line. CI runs only the registry mirror's images, in the Calico e2e lane; elsewhere a green bump says at most that the YAML is valid, not that the image works |
| Python packages (3 files) | `requirements-docs.txt`, `requirements-docs-check.txt`, `claude-usage/requirements.txt` | **Dependabot** (`pip`, weekly, grouped; `mkdocs` majors ignored because Material 9.x requires `mkdocs < 2`). A bump to `requirements-docs.txt` runs the `pages` site build, and a bump to either docs file runs `doc-links`, which includes the render-overflow browser check. No CI job installs `claude-usage/requirements.txt`, so a bump there is unvalidated until someone runs its charts |
| kind version + binary checksum | `KIND_VERSION` / `KIND_BINARY_SHA256` in [`scripts/ci/pins.env`](../../scripts/ci/pins.env), read by the e2e and live-autoscaler drift workflows | **updatecli** ([`updatecli.d/kind.yaml`](../../updatecli.d/kind.yaml), weekly. This PR doubles as the [live-autoscaler drift gate's](testing.md#its-cadence-the-version-bump-not-a-clock) trigger: the autoscaler harness pins no node image, so a kind bump that moves the default node image's Kubernetes minor is the moment `CA_VERSION` must move too) |
| Calico version (3 files) | `CALICO_VERSION` in `pins.env`, the root `Makefile` **and** the fallback in [`scripts/e2e/kind-with-registry.sh`](../../scripts/e2e/kind-with-registry.sh) | **updatecli** ([`updatecli.d/calico.yaml`](../../updatecli.d/calico.yaml), weekly — rewrites all three, so they can't drift) |
| cert-manager version (3 files) | `CERTMANAGER_VERSION` in `pins.env` and `cmd/gmc/Makefile`, and the probe row in [`scripts/dogfood/e2e-mirror-validate.sh`](../../scripts/dogfood/e2e-mirror-validate.sh) | **updatecli** ([`updatecli.d/cert-manager.yaml`](../../updatecli.d/cert-manager.yaml), weekly). Both e2e lanes run in the merge queue, not on the PR, so a green PR has not installed it yet |
| metrics-server version (3 files) | `METRICSSERVER_VERSION` in `pins.env`, `metricsServerVersion` in the e2e suite, and the probe row in `e2e-mirror-validate.sh` | **updatecli** ([`updatecli.d/metrics-server.yaml`](../../updatecli.d/metrics-server.yaml), weekly; checked in the merge queue, as for cert-manager) |
| e2e test images (curl, Vault, OpenTelemetry Collector) | `E2E_*_UPSTREAM_IMAGE` in `pins.env` and the specs' local defaults; curl also in two dogfood scripts and `scripts/dev/validate-egress-ip.sh` | **updatecli** ([`updatecli.d/curl-image.yaml`](../../updatecli.d/curl-image.yaml), [`updatecli.d/vault-image.yaml`](../../updatecli.d/vault-image.yaml), [`updatecli.d/otel-collector-image.yaml`](../../updatecli.d/otel-collector-image.yaml), weekly; checked in the merge queue, as for cert-manager) |
| Kata Containers chart (4 files) | `KATA_VERSION` in [`scripts/dogfood/lib/kata.sh`](../../scripts/dogfood/lib/kata.sh), and the install command in `deploy/kata-ci/` and the [operator guide](../operations/kata-dind-workloads.md) | **updatecli** ([`updatecli.d/kata.yaml`](../../updatecli.d/kata.yaml), weekly). **No auto-merge**: no CI lane runs Kata, so run the dogfood Kata variant on the bump before merging. The [spike runbook](../operations/kata-ci-spike-runbook.md) keeps the version its run was measured on |
| shellcheck version + checksum | `SHELLCHECK_VERSION` / `SHELLCHECK_SHA256` in `pins.env` | **updatecli** ([`updatecli.d/shellcheck.yaml`](../../updatecli.d/shellcheck.yaml), weekly) |
| polaris version + checksum | `POLARIS_VERSION` / `POLARIS_SHA256` in `pins.env` | **updatecli** ([`updatecli.d/polaris.yaml`](../../updatecli.d/polaris.yaml), weekly) |
| syft version + checksum | `SYFT_VERSION` / `SYFT_SHA256` in `pins.env`, read by both `publish.yml` and `security-scan.yml` so the release-time and PR-time SBOM generators can't drift apart | **updatecli** ([`updatecli.d/syft.yaml`](../../updatecli.d/syft.yaml), weekly) |
| cosign version + 4 per-platform digests (3 files) | `COSIGN_VERSION` in the root `Makefile` and in `pins.env` (which both `cosign-release` inputs in [`publish.yml`](../../.github/workflows/publish.yml) read), and the digest table in [`scripts/release/download-cosign.sh`](../../scripts/release/download-cosign.sh) | **updatecli** ([`updatecli.d/cosign.yaml`](../../updatecli.d/cosign.yaml), weekly, rewriting all three, which is what keeps `make cosign-pin-check` green through a bump. The digests come from the release's **signed** checksums file, verified before they are read; see the strategy note below) |
| kubeconform version + checksum | `KUBECONFORM_VERSION` / `KUBECONFORM_SHA256` in `pins.env`, read by [`manifest-validate.yml`](../../.github/workflows/manifest-validate.yml) | **updatecli** ([`updatecli.d/kubeconform.yaml`](../../updatecli.d/kubeconform.yaml), weekly) |
| promtool (Prometheus) version + checksum | `PROMETHEUS_VERSION` / `PROMETHEUS_SHA256` in `pins.env`, read by `manifest-validate.yml` | **updatecli** ([`updatecli.d/prometheus.yaml`](../../updatecli.d/prometheus.yaml), weekly) |
| yamllint version | `YAMLLINT_VERSION` in `pins.env`, read by `manifest-validate.yml` | **updatecli** ([`updatecli.d/yamllint.yaml`](../../updatecli.d/yamllint.yaml), weekly) |
| updatecli CLI version | `UPDATECLI_VERSION` in `pins.env`, read by [`updatecli.yml`](../../.github/workflows/updatecli.yml) | **updatecli** ([`updatecli.d/updatecli.yaml`](../../updatecli.d/updatecli.yaml), weekly). The bump PR runs [`updatecli-dry-run.yml`](../../.github/workflows/updatecli-dry-run.yml) with the new version |
| BuildKit Dockerfile frontend (3 files) | the `# syntax=docker/dockerfile:…` line of the root `Dockerfile` and both `scripts/dogfood/` runner Dockerfiles | **updatecli** ([`updatecli.d/dockerfile-frontend.yaml`](../../updatecli.d/dockerfile-frontend.yaml), weekly) |
| Helm and kubectl in the dogfood e2e runner image | `HELM_VERSION` / `KUBECTL_VERSION` in [`scripts/dogfood/e2e-runner/Dockerfile`](../../scripts/dogfood/e2e-runner/Dockerfile), and the image's tag in both `deploy/dogfood-e2e/overlays/` | **updatecli** ([`updatecli.d/dogfood-e2e-runner.yaml`](../../updatecli.d/dogfood-e2e-runner.yaml), weekly) |
| buildkit builder image digest | `BUILDKIT_IMAGE` in `pins.env`, read by `e2e-reusable.yml`, `security-scan.yml` **and** `publish.yml` | **updatecli** ([`updatecli.d/buildkit.yaml`](../../updatecli.d/buildkit.yaml), weekly) |
| envtest Kubernetes version (3 files) | `ENVTEST_K8S_VERSION` in `pins.env` (read by [`integration-test.yml`](../../.github/workflows/integration-test.yml)) **and** `cmd/gmc/Makefile` + `cmd/agc/Makefile` | **updatecli** ([`updatecli.d/envtest.yaml`](../../updatecli.d/envtest.yaml), weekly — rewrites all three, so they can't drift; resolved from controller-tools' `envtest-releases.yaml`, **no auto-merge** since it moves the tested Kubernetes version — keep it on the same minor as `KIND_NODE_IMAGE`. The review-gated PR doubles as a **latest-Kubernetes compatibility canary**: it runs the integration tier against the newest envtest release, so a green PR confirms the project still works on the latest version) |
| kind node image | `KIND_NODE_IMAGE` in `e2e-reusable.yml` | **manual** (changes the tested Kubernetes version — a deliberate choice; keep the envtest version above on the same Kubernetes minor, and raise the charts' `kubeVersion` floor with it unless another lane tests the old one, which `scripts/e2e/validate-cluster-test.sh` asserts) |
| cluster-autoscaler **patch** (drift harness) | `CA_VERSION` in [`scripts/e2e/autoscaler-cluster.sh`](../../scripts/e2e/autoscaler-cluster.sh) | **updatecli** ([`updatecli.d/cluster-autoscaler.yaml`](../../updatecli.d/cluster-autoscaler.yaml), weekly — moves the patch *within* the pinned minor only, resolved from the registry's own tag list. **No auto-merge**: the PR edits `scripts/e2e/autoscaler-cluster.sh`, which is the [live-autoscaler drift gate's](testing.md#its-cadence-the-version-bump-not-a-clock) path filter, so it exists to run that gate against the new release) |
| cluster-autoscaler **minor** + kwok (drift harness) | `CA_VERSION`'s minor / `KWOK_VERSION` in [`scripts/e2e/autoscaler-cluster.sh`](../../scripts/e2e/autoscaler-cluster.sh) | **manual, prompted by the kind bump** — cluster-autoscaler is released per Kubernetes minor and the harness runs kind's *default* node image, so `CA_VERSION`'s minor is whatever kind ships. A kind bump that moves that minor fails the drift gate on skew; bump `CA_VERSION` to the matching CA minor in the same PR. See [testing.md](testing.md#its-cadence-the-version-bump-not-a-clock) |
| Karpenter (drift harness) | `KARPENTER_VERSION` in [`scripts/e2e/karpenter-cluster.sh`](../../scripts/e2e/karpenter-cluster.sh) | **updatecli** ([`updatecli.d/karpenter.yaml`](../../updatecli.d/karpenter.yaml), weekly — the **latest** upstream release, minor or patch: Karpenter is not released per Kubernetes minor, so there is no minor for the kind bump to own. **No auto-merge**: the PR edits `scripts/e2e/karpenter-cluster.sh`, which is the [drift gate's](testing.md#its-cadence-the-version-bump-not-a-clock) path filter, so it exists to run that gate against the new release) |
| csi-driver-nfs + the NFS server image (shared-storage harness) | `CSI_DRIVER_NFS_VERSION` in [`scripts/e2e/rwx-storage-cluster.sh`](../../scripts/e2e/rwx-storage-cluster.sh), and the digest-pinned image in [`test/rwx-storage/nfs-server.yaml`](../../test/rwx-storage/nfs-server.yaml) | **manual**, per [Deliberately manual pins](#deliberately-manual-pins). Nothing runs this harness on a schedule, so a bump is only meaningful when someone runs `make test-rwx-storage` in the same change |

Dependabot config: [`.github/dependabot.yml`](../../.github/dependabot.yml).

**A new Kubernetes minor waits for controller-runtime.** The Go libraries `k8s.io/*` and `sigs.k8s.io/controller-runtime` only build together at matching minors, and controller-runtime releases later: 0.25.0 came 8 days after Kubernetes 0.37.0.
They have their own Dependabot group, `kubernetes`, so that wait holds back no other Go update.
Leave the PR open while its `unit-test` job fails to compile: Dependabot adds the matching controller-runtime once it is released.
The pairing is the table in [controller-runtime's README](https://github.com/kubernetes-sigs/controller-runtime#compatibility).

### Why CI's tool pins live in `pins.env`

No updatecli manifest writes under `.github/workflows/`. updatecli pushes with the workflow's `GITHUB_TOKEN`, and GitHub refuses that token any write to a workflow file: the `workflows` permission is not one a job's `permissions:` block can grant it.
Until Q1166 every manifest that rewrote a workflow failed at push, so kind, Calico, shellcheck, cosign, syft, buildkit, polaris and envtest went unbumped from June to October 2026.

So the workflows read those pins from [`scripts/ci/pins.env`](../../scripts/ci/pins.env), one `KEY=value` per line.
Each job that needs one loads the file right after checkout with a step that has `id: pins` and runs [`scripts/ci/load-pins.sh`](../../scripts/ci/load-pins.sh).
A `run:` step reads a pin as `$KIND_VERSION`; a `with:` input, cache key or step name reads it as `${{ steps.pins.outputs.KIND_VERSION }}`.
Use the `steps` form there, never `env.<KEY>`: actionlint rejects a reference to a step id the job does not define, so a job missing its `pins` step fails `make actionlint`, where `env.<KEY>` would expand to empty and an action such as cosign-installer would install its own default.

`load-pins.sh` writes every pin to `$GITHUB_ENV`, and that file can set anything a later step inherits, `PATH`, `LD_PRELOAD` and `BASH_ENV` included.
So it accepts only a key ending in `_VERSION`, `_SHA256` or `_IMAGE` whose value holds no whitespace or shell syntax, and fails the job on a malformed line, a duplicate key, or an empty file.

A GitHub App token with `workflows: write` was the alternative, and is not used: it would add a stored secret that can rewrite workflows on any branch, for a change the existing token can already make to any other file.
A pin moved here needs `scripts/ci/pins.env` added to the path filter of every lane that reads it, or a bump that touches only this file goes green without running the lane it bumps.
The supply-chain gates that catch drift on any of these (`vendor-check`, `tidy-check`, `license-notices`, trivy, govulncheck) run in CI and via `make check`.

## Why updatecli, and not just Dependabot

Dependabot only updates dependencies it can recognise inside a package manifest (a `go.mod`, a `Dockerfile` `FROM`, a workflow `uses:`).
Several versions we pin are plain **`KEY=value` lines** in `scripts/ci/pins.env` or Makefile variables — `KIND_VERSION`, `CALICO_VERSION`, `POLARIS_VERSION`, `SHELLCHECK_VERSION` — and Dependabot is blind to them.
Worse, some pair a version with a **companion checksum** (`KIND_BINARY_SHA256`, and the polaris/shellcheck SHAs): even a regex-based bumper would update the version and leave the checksum stale.

[updatecli](https://www.updatecli.io/) closes that gap.
Its declarative manifests resolve an upstream version *and* fetch/compute the matching checksum, then open a PR updating both together — the version+checksum coupling no manifest-aware bot handles.

## The manifests

Each pin gets one `updatecli.d/*.yaml` manifest; the workflow applies them all in one run, opening a separate PR per manifest.
They share a shape:

1. **A version source** — a `githubrelease` source with a `semver` filter that resolves the latest non-prerelease tag of the upstream repo.
2. **(version+checksum pins only) a checksum source** — a `shell` source that `dependson` the version source and, with the resolved tag templated in, produces the matching SHA-256.
   Two strategies, picked per upstream:
   - **Fetch a published checksum** — [`scripts/updatecli/kind-linux-amd64-sha256.sh`](../../scripts/updatecli/kind-linux-amd64-sha256.sh) reads kind's per-binary `kind-linux-amd64.sha256sum` (the value a human would copy by hand).
     Cheap; preferred when the upstream publishes one.
   - **Hash the bytes** — [`scripts/updatecli/sha256-of-url.sh`](../../scripts/updatecli/sha256-of-url.sh) downloads the asset and hashes it, for upstreams (e.g. shellcheck) that publish no checksum file.
   - **Verify a signed checksum file.** [`scripts/updatecli/cosign-release-sha256.sh`](../../scripts/updatecli/cosign-release-sha256.sh) checks the sigstore signature on cosign's `cosign_checksums.txt` before reading a digest out of it, and prints nothing if it does not verify.
     Reach for this where the pin is a trust anchor rather than a convenience.
     Both cheaper strategies trust bytes fetched from the release, and a GitHub release asset stays mutable for an existing tag (Q126/Q127): tolerable for a linter, not for the binary that verifies every release this repo publishes.
     The verifier is the *currently pinned* cosign, downloaded by a `make cosign` step in the workflow, so the chain is anchored in the pin being replaced rather than in the release being fetched.
     The signed file is trustworthy where the asset is not because sigstore signs `cosign_checksums.txt` keylessly, and neither that signature nor its transparency-log entry is the release author's to rewrite.
     The sigstore project signs its releases under a Google service-account identity rather than a GitHub Actions workflow identity (measured on v2.5.2 and v3.1.4), and the script pins that identity and its issuer, so a change of release identity fails closed.
     It reads the signature from one Sigstore bundle, `cosign_checksums.txt.sigstore.json`: v3 releases ship only that and v2 releases only a detached pair, so a v2 tag 404s and fails closed too.
     The pinned v3.1.4 verifies the bundle with `--new-bundle-format`, which v3 accepts as deprecated; passing it names the format rather than leaving it to detection.
3. **File targets** — regex-replace each pin in place and open one PR.
   When a manifest's targets read more than one source, give each target a `dependson: ['source#<id>']` for every source it does not read itself but must not move without, such as a version target waiting on its checksum.
   Otherwise updatecli may edit the version first, and if the checksum lookup then fails it still pushes that half-finished edit to the bump branch, where a PR may already be open.

Not every source is a `githubrelease`: `yamllint.yaml` reads git tags, the three test-image manifests read the registry's tag list, and four manifests need more explanation.
[`buildkit.yaml`](../../updatecli.d/buildkit.yaml) pins a Docker image *digest*, not a release tarball, so its source is a `dockerdigest` (resolving the current digest of the floating `buildx-stable-1` tag); it still ends in a file target, rewriting the `@sha256:…` suffix of `BUILDKIT_IMAGE` in `pins.env`.
[`envtest.yaml`](../../updatecli.d/envtest.yaml) has no GitHub release to track (envtest binaries are an index, not tagged releases), so its source is a `shell` script ([`scripts/updatecli/latest-envtest-version.sh`](../../scripts/updatecli/latest-envtest-version.sh)) that reads controller-tools' `envtest-releases.yaml` and prints the latest stable `1.<minor>.x` — guaranteeing the chosen minor has published binaries — then rewrites `ENVTEST_K8S_VERSION` in `pins.env` and both controller Makefiles.

[`cluster-autoscaler.yaml`](../../updatecli.d/cluster-autoscaler.yaml) is the only manifest that resolves a version **relative to the pin it is replacing**.
It reads the current `CA_VERSION` out of [`scripts/e2e/autoscaler-cluster.sh`](../../scripts/e2e/autoscaler-cluster.sh) with a `file` source, then hands it to [`scripts/updatecli/latest-cluster-autoscaler-patch.sh`](../../scripts/updatecli/latest-cluster-autoscaler-patch.sh), which returns the newest patch published **inside that same Kubernetes minor** — never a newer minor, never older than the pin.
The minor belongs to the kind bump (cluster-autoscaler ships one series per Kubernetes minor, and the harness runs kind's default node image), so letting this manifest cross one would manufacture exactly the version skew the drift gate exists to report.
Both invariants are asserted by `scripts/updatecli/latest-cluster-autoscaler-patch-test.sh` under `make scripts-test`.
Its source is the registry's own OCI tag list rather than GitHub releases: the harness pulls `registry.k8s.io/autoscaling/cluster-autoscaler`, a git tag exists before its image is published, and the release tags (`cluster-autoscaler-1.36.1`) are not semver anyway.

[`dogfood-e2e-runner.yaml`](../../updatecli.d/dogfood-e2e-runner.yaml) also raises a tag, because an edit to that Dockerfile needs a new one ([Dogfood runner images](building.md#dogfood-runner-images)).
[`next-e2e-runner-tag.sh`](../../scripts/updatecli/next-e2e-runner-tag.sh) works the tag out from `main`, not from an open bump PR, so a PR left unmerged for weeks is not raised again each week.
Its kubectl takes the newest patch of `KIND_NODE_IMAGE`'s Kubernetes minor, so a new node image moves it on the next run.
Helm takes the newest release, majors included.

| Manifest | Pins | Checksum strategy |
|---|---|---|
| [`kind.yaml`](../../updatecli.d/kind.yaml) | `KIND_VERSION` + `KIND_BINARY_SHA256` in `pins.env` | published `.sha256sum` |
| [`calico.yaml`](../../updatecli.d/calico.yaml) | `CALICO_VERSION` in `pins.env`, the root `Makefile` and `kind-with-registry.sh` | none (version-only) |
| [`cert-manager.yaml`](../../updatecli.d/cert-manager.yaml) | `CERTMANAGER_VERSION` in `pins.env` and `cmd/gmc/Makefile`, and the mirror probe | none (version-only) |
| [`metrics-server.yaml`](../../updatecli.d/metrics-server.yaml) | `METRICSSERVER_VERSION` in `pins.env`, the e2e suite's constant, and the mirror probe | none (version-only) |
| [`curl-image.yaml`](../../updatecli.d/curl-image.yaml), [`vault-image.yaml`](../../updatecli.d/vault-image.yaml), [`otel-collector-image.yaml`](../../updatecli.d/otel-collector-image.yaml) | the e2e test images in `pins.env` and each default that mirrors them | none (tag-only; `dockerimage`, so a version is taken only once its image exists) |
| [`kata.yaml`](../../updatecli.d/kata.yaml) | the kata-deploy chart version in the dogfood installer and the docs that quote it | none (version-only) |
| [`shellcheck.yaml`](../../updatecli.d/shellcheck.yaml) | `SHELLCHECK_VERSION` + `SHELLCHECK_SHA256` | hash the tarball |
| [`polaris.yaml`](../../updatecli.d/polaris.yaml) | `POLARIS_VERSION` + `POLARIS_SHA256` | published `checksums.txt` line |
| [`kubeconform.yaml`](../../updatecli.d/kubeconform.yaml) | `KUBECONFORM_VERSION` + `KUBECONFORM_SHA256` in `pins.env` | published `CHECKSUMS` line |
| [`prometheus.yaml`](../../updatecli.d/prometheus.yaml) | `PROMETHEUS_VERSION` + `PROMETHEUS_SHA256` in `pins.env` | published `sha256sums.txt` line |
| [`yamllint.yaml`](../../updatecli.d/yamllint.yaml) | `YAMLLINT_VERSION` in `pins.env` | none (version-only; `gittag`, since yamllint publishes tags and no GitHub releases) |
| [`updatecli.yaml`](../../updatecli.d/updatecli.yaml) | `UPDATECLI_VERSION` in `pins.env` | none (version-only; updatecli-action downloads the CLI by version) |
| [`syft.yaml`](../../updatecli.d/syft.yaml) | `SYFT_VERSION` + `SYFT_SHA256` in `pins.env` | published `syft_<version>_checksums.txt` line |
| [`cosign.yaml`](../../updatecli.d/cosign.yaml) | `COSIGN_VERSION` in the `Makefile` and `pins.env`, and the four per-platform digests in `download-cosign.sh` | signature-verified `cosign_checksums.txt` lines (one shell source per platform) |
| [`dockerfile-frontend.yaml`](../../updatecli.d/dockerfile-frontend.yaml) | the `docker/dockerfile` tag and digest in three Dockerfiles | none (`dockerimage` picks the tag, then `dockerdigest` resolves its digest) |
| [`dogfood-e2e-runner.yaml`](../../updatecli.d/dogfood-e2e-runner.yaml) | `HELM_VERSION` + `KUBECTL_VERSION` in `scripts/dogfood/e2e-runner/Dockerfile`, and the image's tag in every e2e overlay | none (version-only; `shell` sources pick the kubectl patch and the next tag) |
| [`buildkit.yaml`](../../updatecli.d/buildkit.yaml) | `BUILDKIT_IMAGE` digest in `pins.env` | none (`dockerdigest` resolves the digest directly) |
| [`envtest.yaml`](../../updatecli.d/envtest.yaml) | `ENVTEST_K8S_VERSION` in `pins.env` and both controller Makefiles | none (version-only; `shell` source from the envtest-releases index) |
| [`cluster-autoscaler.yaml`](../../updatecli.d/cluster-autoscaler.yaml) | `CA_VERSION` patch in `scripts/e2e/autoscaler-cluster.sh` | none (version-only; `file` source reads the current pin, `shell` source resolves the newest patch in its minor from the registry tag list) |
| [`karpenter.yaml`](../../updatecli.d/karpenter.yaml) | `KARPENTER_VERSION` in `scripts/e2e/karpenter-cluster.sh` | none (version-only; `githubrelease` — the harness builds from the git tag, so the repo's releases are the datasource) |

**Gate tools open PRs that may go red.** shellcheck, polaris, kubeconform and yamllint are lint/scan gates: a new release can add findings.
The bump PR running CI is exactly the point — a human adopts the new version (fixing or justifying the new findings) or holds it, instead of the pin silently rotting.
`cluster-autoscaler.yaml` and `karpenter.yaml` are the strongest form of this: the bump is not a refresh with a test attached, it *is* the experiment.
Their PRs exist so the [live-autoscaler drift gate](testing.md#its-cadence-the-version-bump-not-a-clock) installs the new release and checks whether upstream reworded the event vocabulary the capacity gate matches on.

### The cosign and syft pins

[`cosign.yaml`](../../updatecli.d/cosign.yaml) is the only thing that bumps cosign.
`make cosign-pin-check` ([`scripts/ci/check-cosign-pin.sh`](../../scripts/ci/check-cosign-pin.sh)) holds the three copies to *each other*, not to upstream.
In `download-cosign.sh` the version sits inside each digest's case key (`"v3.1.4 darwin-arm64"`), so each of the manifest's four digest targets rewrites the version and its digest in one substitution.

The pin check is scoped to cosign on purpose.
`CALICO_VERSION` and `CERTMANAGER_VERSION` are also Makefile pins duplicated into `pins.env`, and their manifests rewrite every copy together; a general cross-file pin gate is a larger change.

cosign's dependency tree is too large to vendor, so `make cosign` downloads it at the pinned version rather than building it from `tools/`.
The pin is a make variable with no file to depend on, so the rule depends on a sentinel, `.build/cosign-<version>.pin`, that carries the resolved version in its name.
The download then fires when the version changes, a `COSIGN_VERSION=` override included, and only then.
A failed download leaves the sentinel newer than the binary, so the next invocation retries.

`publish.yml` and `security-scan.yml` both install syft from the pinned tarball through [`scripts/fetch/download-verified.sh`](../../scripts/fetch/download-verified.sh), not through `anchore/sbom-action`'s `syft-version` input, whose installer has no retry.
So [`syft.yaml`](../../updatecli.d/syft.yaml) is the only thing that moves the syft pin.

### Running it locally

`make updatecli-dry-run` resolves every source and prints the edit each target would make to this checkout, unmerged changes included.
It opens no PR and writes nothing.
It needs updatecli on `PATH`, at `UPDATECLI_VERSION` or newer; `scripts/ci/check-tools.sh updatecli` checks that and prints the install command:

```bash
make cosign
UPDATECLI_GITHUB_TOKEN="$(gh auth token)" make updatecli-dry-run
```

To run one manifest, call [`scripts/updatecli/dry-run.sh`](../../scripts/updatecli/dry-run.sh) with its path.
A plain `updatecli diff` is not a substitute: it reads the target files from a fresh clone of `main`, so it cannot test a branch.

Without updatecli installed, open the PR: [`updatecli-dry-run.yml`](../../.github/workflows/updatecli-dry-run.yml) does the same on any PR that changes a manifest, a `scripts/updatecli/` script or `pins.env`.
It is not a required check, because it fails when an upstream it queries is down.

The scheduled [`updatecli.yml`](../../.github/workflows/updatecli.yml) workflow runs `apply` weekly (Mondays, after the Dependabot wave); `workflow_dispatch` with `dry_run: true` runs `diff` against `main`.

## Adding a pin

`make pin-updaters-check` fails on a pinned version nothing moves.
Give the pin one of these:

- an `updatecli.d/` file target whose `matchpattern` matches the pin's line, in every file that repeats it
- a directory in the matching [`.github/dependabot.yml`](../../.github/dependabot.yml) entry
- a name in backticks under [Deliberately manual pins](#deliberately-manual-pins), with the reason: the pin's key, its file, or the untagged image of a `FROM` line

It also fails when a `matchpattern` stops matching its file.

It finds a pin by its shape, so give a new one a name it reads.
It reads `*_VERSION`, `*_SHA256`, `*_IMAGE` and `*_UPSTREAM` assignments in shell scripts, Makefiles, Dockerfiles, `pins.env` and workflow `env:` blocks, plus `go.mod` files, requirements files, Dockerfile `FROM` and `# syntax=` lines, and `image:` in Kubernetes manifests.
It does not see a version held in a Go constant, a workflow `with:` input, a `*_DIGEST` variable, or a command quoted in a doc.

## Operating notes

- **Repo setting prerequisite.** updatecli opens PRs with the default `GITHUB_TOKEN`, so *Settings → Actions → General → "Allow GitHub Actions to create and approve pull requests"* must be enabled.
- **The bump PR's checks are created and then withheld.** updatecli opens the PR with the default `GITHUB_TOKEN`, and GitHub creates that PR's workflow runs and then holds every one at `action_required` until a maintainer approves.
  It is the same hold a `GITHUB_TOKEN` *push* gets, whose mechanism is in [go-workspaces.md](go-workspaces.md#both-bot-pushes-leave-the-checks-withheld-pending-approval) and whose detection gap is Q1052.
  An empty check list on one of these PRs is therefore a hold rather than a workflow that never fired, and it never clears on its own.
  Release the runs with **Approve and run** on the checks tab, which starts the ones already sitting on the head rather than queueing a second full set.
  **On a kind, cluster-autoscaler, or Karpenter bump this step is the whole point, not a formality:** those PRs are the only triggers the [live-autoscaler drift gate](testing.md#its-cadence-the-version-bump-not-a-clock) has, so merging one without releasing the checks is the one path that lets an upstream vocabulary reword through unobserved.
  Measured 2026-09-04 on [#1695](https://github.com/actions-gateway/github-actions-gateway/pull/1695), the only `GITHUB_TOKEN`-authored pull request this repo has opened to date: 13 runs were created with the PR at 2026-08-24T07:34:43Z, every one at `action_required`, and were released in place as attempt 2 on 2026-08-26T16:27:33Z.
  A close and reopen followed eleven minutes later and queued a second set of 13 runs that started immediately, so reopening is the costlier click rather than a broken one.
  It cannot say whether reopening *alone* would release a PR nobody has approved, because that one had already been approved when it happened.
  A stored App token would remove the hold; it is deliberately not used yet (one more secret to manage), matching the go-sync rationale.
- **Run the e2e lanes before enqueueing a bump they consume.** That is cert-manager, metrics-server, Calico, kind, buildkit and the three test images.
  The lanes skip on a PR and run in the merge queue, so a bad bump is otherwise found by an eviction.
  Dispatch both on the bump branch: `gh workflow run e2e-test.yml --ref <branch>` and `gh workflow run e2e-calico.yml --ref <branch>`.
- **Triage cadence.** updatecli is scheduled just after Dependabot so all dependency PRs land together and are reviewed in one weekly pass.
- **A stale Go bump PR rebases itself, but never merge one by hand.** The vendor sync commit makes Dependabot disown the branch, so a Go bump PR left unmerged while `main` moves cannot self-rebase.
  It then strands either as a conflict, or as a cleanly mergeable PR that is permanently red, which happens where a required gate reads state that moves on its own: `release-pins-check` compares the install pins against the newest stable tag, so tagging a release reddens every branch based before it (Q1118).
  [`dependabot-rebase-stale.yml`](../../.github/workflows/dependabot-rebase-stale.yml) replays the bumps of both onto current `main` instead (Q427).
  Resolving that conflict by hand can silently downgrade a module; see [go-workspaces.md](go-workspaces.md#a-synced-branch-stops-auto-rebasing-and-is-rebased-for-you).
- **Manifest rot.** A manifest is bespoke: if an upstream renames a release asset or changes its checksum-file layout, the run fails or no-ops.
  A failed run opens an issue labelled `updatecli`, comments on it each week the run stays red, and closes it on the next pass.
  It is not a flake to rerun: the run's summary names the manifest that broke, and that manifest's pins get no PR until it is fixed.
  A green run with no PR for a long-stale pin raises nothing, so it is still worth a look.
  The issue exists because all 27 scheduled runs from June to December 2026 failed with nobody told, the last nine on one undefined `scmid` in `envtest.yaml`.
  `make scripts-test` now checks that every `scmid` is defined.

## Deliberately manual pins

These are pinned but **not** on the updatecli cadence, for a concrete reason rather than because automation is missing:

- **`KIND_NODE_IMAGE`** — the node image a kind release recommends lives in its release notes, not a clean datasource, and bumping it changes the tested Kubernetes version (and the Calico compatibility window).
  Review and bump it by hand in the kind updatecli PR when the Kubernetes version should move.
- **`CA_VERSION`'s Kubernetes minor, and `KWOK_VERSION`** (both copies — its twin in [`scripts/e2e/karpenter-cluster.sh`](../../scripts/e2e/karpenter-cluster.sh) is kept the same), in [`scripts/e2e/autoscaler-cluster.sh`](../../scripts/e2e/autoscaler-cluster.sh) — the cluster-autoscaler and kwok releases behind the [live-autoscaler drift gate](testing.md#the-live-autoscaler-drift-gate). cluster-autoscaler ships one release series per Kubernetes minor and the harness runs kind's *default* node image, so the minor is not this pin's to choose: it follows `KIND_NODE_IMAGE`'s and moves by hand, in the kind bump PR, with `make test-autoscaler` run in the same change.
  Only the **patch** inside that minor is automated ([`cluster-autoscaler.yaml`](../../updatecli.d/cluster-autoscaler.yaml)) — the version move is what triggers the gate, so patch releases that no one pinned used to go untested until the next minor came round (Q483).
- **`CSI_DRIVER_NFS_VERSION`** in [`scripts/e2e/rwx-storage-cluster.sh`](../../scripts/e2e/rwx-storage-cluster.sh), and the digest-pinned NFS server image in [`test/rwx-storage/nfs-server.yaml`](../../test/rwx-storage/nfs-server.yaml): the storage backend behind the [shared worker storage validation](testing.md#the-shared-worker-storage-validation).
  Deliberately off the cadence rather than pending automation: unlike the autoscaler harnesses, this one detects nothing about upstream.
  It answers whether GAG's worker pod shape mounts an RWX volume, and the driver is scaffolding for that question rather than its subject.
  A bump is worth taking when the worker pod's volume or security handling changes, and only alongside a `make test-rwx-storage` run in the same PR.
- **`COSIGN_COMPAT_VERSION`** and its four digests (`COSIGN_COMPAT_DARWIN_AMD64_SHA256`, `COSIGN_COMPAT_DARWIN_ARM64_SHA256`, `COSIGN_COMPAT_LINUX_AMD64_SHA256`, `COSIGN_COMPAT_LINUX_ARM64_SHA256`) in `pins.env`: the old cosign that a release is checked against, because operators still run it.
  Moving it forward would drop the version it exists to test.
- **`ghcr.io/actions-gateway/dogfood-runner`**, the base image of the dogfood e2e runner: this project builds it, so its tag moves in the pull request that changes it ([Dogfood runner images](building.md#dogfood-runner-images)).
  The `dogfood-images` workflow fails when that tag is missed.
- **`OOM_REPORTER_VERSION`** in [`scripts/dogfood/lib/oom-reporter.sh`](../../scripts/dogfood/lib/oom-reporter.sh): this project's own release, moved after the release it names is published.
- **`MANIFEST_K8S_VERSION`** in [`scripts/manifest/manifest-validate.sh`](../../scripts/manifest/manifest-validate.sh): the oldest Kubernetes version the charts support, so it moves with their `kubeVersion` floor.
