# gate-lists.mk — the gate and suite lists `make check` derives from.
#
# A registry: every PR that adds a gate or a suite appends one entry. .gitattributes
# routes this file to the `gatelists` merge driver, which merges the entries as a set
# and keeps CHECK_HEAVY_GATES in order (scripts/ci/git-merge-gate-lists.sh, installed
# per clone by `make merge-driver`). Routing is per file, so this file holds nothing
# but the lists the driver owns. See
# docs/development/maintaining-backlog.md § And for `mk/gate-lists.mk`.

# What `make check` runs: the fast gates concurrently through
# scripts/ci/run-parallel.sh, then the heavy phases in order, each holding a
# machine-wide build slot. These two variables are the
# single source of truth, and `make list-gates` renders them with each gate's own
# `##` description.
#
# Adding a gate: append it here. `gate-lists-check` reconciles the recipe, the
# .PHONY declarations, the doc pointer and `.github/workflows/` against these lists.
# A gate that is deliberately local-only says so with `# ci-scope: none` above its
# .PHONY. The workflow that runs a gate must also declare `merge_group`, or the
# queue's candidate merge is never held to it; `# merge-queue-scope: none` is that
# rule's declaration. See docs/development/testing.md § The gate-list gate and
# § The `make check` pre-review gate.
CHECK_FAST_GATES := roadmap-check \
                    plan-index-check no-plan-refs-check \
                    go-version-check license-header-check conflict-markers-check \
                    comment-provenance-check comment-header-check \
                    comment-body-check \
                    test-cache-inputs-check \
                    path-filters-check gate-lists-check shellcheck \
                    errexit-prologue-check \
                    actionlint uses-pinned-check cosign-pin-check \
                    publish-digest-check \
                    chart-crds-check chart-rbac-check chart-webhook-check \
                    codegen-check api-reference-check scripts-test claude-usage-test \
                    doc-links release-pins-check em-dash-check page-density-check \
                    script-docs-check script-modes-check queue-rules-check queue-lint \
                    queue-claims-check \
                    getting-started-check \
                    semver-floor-sources-check template-library-check \
                    registry-mirror-render-check \
                    md-reflow-check comparison-stamps-check promql-check \
                    metric-reference-check event-runbook-check rung-order-check \
                    doc-toc-check make-targets-check card-bullets-check \
                    agc-names-check tier-claims-check design-scope-check \
                    row-commits-check \
                    endpoint-parity-check \
                    release-notes-check \
                    dashboard-render-check dashboard-tables-check \
                    tool-pin-check \
                    release-ladder-check \
                    vendored-skills-check \
                    registry-mirror-wiring-check \
                    registry-mirror-catalog-deny-check \
                    webhook-versions-check \
                    chart-values-docs-check \
                    oomreporter-imports-check \
                    oomreporter-reasons-check \
                    webhook-selectors-check \
                    gate-needs-check \
                    gha-cache-render-check \
                    pin-updaters-check

CHECK_HEAVY_GATES := build-tags-check api-fields-check lint cover-check

# The complete set of gates a docs/queue/-only change can fail, so a backlog
# edit can be verified in seconds instead of waiting out the full `make check`:
#   queue-lint            the store's own format: frontmatter, rank, title cap, a target that no longer resolves
#   queue-rules-check     a flake item vanished, a plan's last item left its index row open, a label is undeclared, a row link the site build cannot resolve
#   roadmap-check         an item changed status or vanished while a roadmap bullet still names it
#   plan-index-check      the last item citing a plan went away, so archival is owed
#   conflict-markers-check a marker survived an Edit-based conflict resolution
#   doc-links             an item's target or a plan link broke while items moved
#   em-dash-check         an item's notes pushed the file over its baseline ceiling
#   md-reflow-check       an item body written as one paragraph rather than one sentence per line
#   page-density-check    an admonition run, or a stat tile repeated across pages
#   release-ladder-check  an item revived or re-parked while release-ladder.md still sorts it the old way,
#                         or a gate label added or dropped without its release plan's scope ledger
# Every entry is also in CHECK_FAST_GATES, so this is a strict subset of `make
# check` and never a second opinion. `gate-lists-check` derives completeness from
# the pathspec each gate's script hands git, so a new docs-wide gate cannot omit
# itself. docs/development/maintaining-backlog.md names this comment as the one
# copy of the per-gate list.
QUEUE_GATES := queue-lint queue-rules-check queue-claims-check row-commits-check \
                 roadmap-check plan-index-check \
                 conflict-markers-check doc-links em-dash-check md-reflow-check \
                 page-density-check doc-toc-check \
                 release-ladder-check

# The gates a prose change can fail, for the same reason QUEUE_GATES exists one
# rung over: they cost seconds each, and `make check` runs them at its very end.
#   doc-links            a relative link re-based by a move, or a dangling #QNNN
#   plan-index-check     a plan doc left active with no Queue row citing it
#   row-commits-check    a row deleted by a branch with no commit recording the closure
#   no-plan-refs-check   code or a workflow comment citing a plan path that moved
#   em-dash-check        a file pushed over its baseline ceiling, or a new doc over the density rule
#   getting-started-check an install-doc block that lost its gag:verify annotation, or dropped below the executed floor
#   md-reflow-check      prose that is not sentence-per-line
#   page-density-check   an admonition wall, or a stat tile repeated across pages
#   release-pins-check   an install/upgrade page pinning a superseded release
#   release-notes-check  a release note with a duplicate h1, a dead in-page anchor, or a `v`-prefixed chart version
#   doc-toc-check        a heading added to a page that its own hand-kept index never gained
#   make-targets-check   prose naming a `make` target that exists in no Makefile
#   card-bullets-check   a .gag-pillars card bullet too long for the column it renders in
#   agc-names-check      an AGC Deployment named for v1 in an operator doc with no version label
#   tier-claims-check    a prose tier claim whose canonical section has moved tiers under it
#   design-scope-check   an operator-visible scope statement added under docs/design/ alone
#   row-commits-check    a row deleted by a branch with no commit recording the closure
#   dashboard-tables-check the dashboard doc's panel tables drifted from the shipped dashboard JSON
#   conflict-markers-check a marker survived an Edit-based conflict resolution
#   release-ladder-check an edit to release-ladder.md's punted table or its stated counts, a scope ledger's Gates? cell, or a pre-flight table
#   roadmap-check        a roadmap or features.md bullet over its word cap, or naming an item that moved
#   comparison-stamps-check an ARC-column verdict in why-gag.md left without a version and date
#   promql-check         an alert renamed in observability-alerting.md or the runbook but not in the rule
#   metric-reference-check a metric's entry removed from observability-metrics.md
#   event-runbook-check  an Event reason's entry removed from troubleshooting.md
#   rung-order-check     the admission ladder's rungs listed in 04-operational-flows.md in an order Admit does not walk
#   api-reference-check  docs/reference/api.md hand-edited away from what controller-gen renders
#   gate-lists-check     testing.md stopping short of citing the list targets it must name
#   queue-lint           an item's frontmatter, rank, title cap or target broken by a row edit
#   queue-rules-check    a row filed wearing a label docs/queue/README.md never declared, or carrying a link that leaves docs/ and points back into it
#   queue-claims-check   an id this branch adds that holds no refs/queue-ids claim
# Every entry is also in CHECK_FAST_GATES, so like QUEUE_GATES this is a strict
# subset of `make check` and never a second opinion. `gate-lists-check` holds the
# list to both directions, reading the subject a gate hardcodes as well as the
# pathspecs it hands git. The store is a tree of pages under docs/, so this list
# contains QUEUE_GATES outright; neither derivation reaches the three queue-* gates,
# so `gate-lists-check` rule 12 asserts the containment.
DOCS_GATES := doc-links plan-index-check no-plan-refs-check em-dash-check \
              getting-started-check \
              queue-lint queue-rules-check queue-claims-check \
              md-reflow-check page-density-check release-pins-check \
              release-notes-check doc-toc-check make-targets-check \
              card-bullets-check dashboard-tables-check \
              agc-names-check tier-claims-check design-scope-check \
              row-commits-check \
              conflict-markers-check \
              release-ladder-check \
              roadmap-check comparison-stamps-check promql-check \
              metric-reference-check event-runbook-check rung-order-check \
              api-reference-check gate-lists-check

# Behavioural assertions for the scripts/ tree that shellcheck (a linter) cannot
# express; each suite's own header says what it holds and why. Lightweight pure-bash
# checks, part of `check` and the CI shellcheck job. The suites are independent and
# each isolates its own scratch state (mktemp -d, or a $$-suffixed dir under tmp/),
# so they run concurrently, with run-parallel.sh labelling each line by its suite.
#
# This variable is the single source of truth for what `make scripts-test` runs, so
# adding a suite is one edit here. `make list-script-tests` renders it, and
# `gate-lists-check` reconciles it against the scripts/**/*-test.sh files on disk,
# both ways.
SCRIPTS_TESTS := agent/claude-go-throttle-hook-test agent/local-throttle-test \
                 agent/foreground-guard-patterns-test \
                 agent/pr-requeue-eligible-test agent/record-launch-test \
                 agent/pr-mergeability-watch-test \
                 agent/wait-for-run-test \
                 agent/qos-cluster-probe-test agent/validate-throttle-test \
                 ci/check-conflict-markers-test ci/check-dep-advisory-test \
                 ci/check-path-filters-test ci/dependabot-rebase-stale-test \
                 ci/dependabot-deps-sync-test \
                 ci/gate-list-test ci/shellcheck-scripts-test \
                 lib/module-list-test \
                 ci/check-errexit-prologue-test ci/check-tools-test \
                 ci/git-merge-gate-lists-test \
                 docs/git-merge-script-index-test \
                 ci/check-uses-pinned-test ci/check-cosign-pin-test ci/load-pins-test \
                 ci/check-publish-digest-test \
                 ci/run-parallel-test ci/steady-tree-test ci/check-fixture-maintenance-test \
                 ci/check-script-modes-test \
                 ci/check-template-library-test \
                 ci/workflow-acting-steps-test \
                 ci/workflow-publish-steps-test \
                 dev/ci-wait-report-test \
                 manifest/check-registry-mirror-render-test \
                 docs/backlog-metrics-test docs/check-comparison-stamps-test \
                 docs/check-doc-links-test \
                 docs/check-em-dash-test docs/check-page-density-test \
                 docs/check-doc-toc-test docs/check-make-targets-test docs/check-card-bullets-test manifest/check-dashboard-tables-test \
                 docs/check-agc-names-test docs/check-tier-claims-test docs/check-design-scope-test \
                 docs/check-row-commits-test \
                 docs/check-release-links-test \
                 docs/check-render-overflow-test \
                 docs/check-release-pins-test \
                 docs/check-roadmap-test docs/check-no-plan-refs-in-code-test \
                 docs/check-plan-index-test docs/check-script-docs-test \
                 docs/alloc-queue-id-test \
                 docs/find-duplicate-rows-test \
                 docs/git-merge-plan-index-test docs/git-merge-roadmap-test \
                 docs/check-queue-rules-test \
                 docs/queue-unblock-test docs/reconcile-queue-rows-test \
                 docs/queue-test docs/rank-vectors-test \
                 docs/release-gates-hook-test docs/release-version-hook-test \
                 docs/source-links-hook-test docs/offline-links-hook-test \
                 docs/table-pipes-hook-test \
                 dogfood/validate-release-test dogfood/wait-for-publish-test dogfood/pool-test dogfood/workers-test \
                 dogfood/validate-release-signal-test \
                 dogfood/nodes-test dogfood/quota-test \
                 dogfood/gmc-test dogfood/runner-image-test \
                 dogfood/setup-test dogfood/e2e-setup-test \
                 dogfood/runner-build-test \
                 dogfood/start-test dogfood/e2e-start-test dogfood/e2e-stop-test \
                 dogfood/e2e-mirror-validate-test \
                 dogfood/delete-test dogfood/e2e-run-watch-test \
                 dogfood/release-status-test dogfood/release-sentinel-test \
                 dogfood/soak-readings-test \
                 dogfood/lease-test \
                 dogfood/ci-identity-setup-test \
                 e2e/e2e-github-cleanup-test e2e/e2e-report-summary-test \
                 e2e/fetch-github-meta-test \
                 e2e/progress-watch-test e2e/validate-cluster-test \
                 fetch/download-verified-test fetch/pull-image-with-retry-test \
                 fetch/prepull-manifest-images-test fetch/backfill-image-content-test \
                 manifest/check-promql-test \
                 pages/verify-pages-artifact-test pages/verify-pages-live-test \
                 pages/tag-deploy-inputs-test \
                 go/check-codegen-drift-test go/go-tidy-check-test \
                 go/check-test-cache-inputs-test \
                 go/prepare-restored-cache-test \
                 go/coverage-test go/go-lint-scope-test go/go-test-run-filter-test \
                 go/go-test-integration-test \
                 go/go-vet-tags-test go/go-work-tidy-test go/vendor-sync-test \
                 release/api-surface-since-test release/operator-caveats-since-test \
                 release/download-cosign-test release/release-delta-test \
                 release/verify-release-test release/verify-published-docs-test \
                 release/check-artifact-unchanged-test release/check-gates-green-test \
                 release/check-candidate-covers-main-test release/check-runner-window-test release/check-vuln-policy-test \
                 release/check-validated-candidate-test \
                 release/fetch-gate-evidence-test \
                 release/render-release-body-test release/check-release-notes-test \
                 release/check-release-digests-test release/bake-chart-digests-test \
                 release/check-pre-tag-test \
                 updatecli/latest-cluster-autoscaler-patch-test \
                 docs/check-metric-reference-test docs/check-event-runbook-test \
                 docs/check-rung-order-test \
                 e2e/check-endpoint-parity-test \
                 manifest/check-dashboard-render-test \
                 ci/check-tool-pins-test \
                 updatecli/cosign-release-sha256-test \
                 updatecli/manifests-test \
                 updatecli/sha256-from-checksums-test \
                 docs/check-release-ladder-test \
                 ci/check-vendored-skills-test \
                 docs/doc-blocks-test \
                 dogfood/e2e-mirror-hits-test dogfood/e2e-mirror-clients-test \
                 lib/registry-mirror-test \
                 lib/common-test \
                 lib/serialize-heavy-build-test \
                 manifest/check-registry-mirror-wiring-test \
                 manifest/check-registry-mirror-catalog-deny-test \
                 manifest/check-webhook-versions-test \
                 manifest/check-chart-values-docs-test \
                 manifest/check-webhook-selectors-test \
                 e2e/egress-negatives-test e2e/mirror-timing-test \
                 lib/merge-driver-common-test \
                 ci/check-gate-needs-test \
                 agent/record-launch-guard-test \
                 lib/retry-test \
                 manifest/check-gha-cache-render-test \
                 go/check-oomreporter-imports-test \
                 go/check-oomreporter-reasons-test \
                 ci/check-comment-provenance-test \
                 ci/check-comment-header-test \
                 ci/check-comment-body-test \
                 lib/bounded-test \
                 ci/check-pin-updaters-test updatecli/dry-run-test \
                 dogfood/kata-plain-check-test \
                 updatecli/e2e-runner-sources-test
