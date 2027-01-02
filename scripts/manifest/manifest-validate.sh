#!/usr/bin/env bash
#
# Validate the shipped install artifact: yamllint over the controller-gen
# manifests and chart, kubeconform schema-validation of every chart render,
# helm lint, and the fail-closed digest-pinning assertion. Backs
# `make manifest-validate` and mirrors the CI `validate` job in
# .github/workflows/manifest-validate.yml exactly so local and CI verdicts
# match. Requires yamllint, kubeconform, and helm on PATH.
#
# What each layer covers, and why the plain-YAML files under cmd/*/config/ are
# validated standalone: docs/development/testing.md § "Install-artifact
# validation".
#
# Env:
#   MANIFEST_K8S_VERSION   Kubernetes version kubeconform validates against
#                          (default 1.35.0 — the chart's kubeVersion floor in
#                          Chart.yaml: validating against the oldest supported
#                          version catches a field that does not exist there).
#   KUBECONFORM_CACHE      Directory persisting kubeconform's downloaded JSON
#                          schemas between runs (CI points it at a cached path
#                          to avoid re-downloading the schema set every run);
#                          empty by default for local use.
#   POLARIS_RENDER_DIGEST  Placeholder digest used for the digest-pinned chart
#                          renders — see scripts/lib/common.sh.
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
cd "$REPO_ROOT"
# shellcheck source=scripts/lib/common.sh
source "$REPO_ROOT/scripts/lib/common.sh"

require_cmd yamllint "https://yamllint.readthedocs.io/en/stable/quickstart.html"
require_cmd kubeconform "https://github.com/yannh/kubeconform#installation"
require_cmd helm "https://helm.sh/docs/intro/install/"

MANIFEST_K8S_VERSION="${MANIFEST_K8S_VERSION:-1.35.0}"
KUBECONFORM_CACHE="${KUBECONFORM_CACHE:-}"

chart="$REPO_ROOT/charts/actions-gateway"
# The opt-in v2 (actions-gateway.com) CRD chart, shipped separately so its
# large pod-template CRDs do not push the main chart's Helm release past the 1 MiB
# limit. CRD-only: no images, no digest pinning.
crds_v2_chart="$REPO_ROOT/charts/actions-gateway-crds-v2"
# The node reporter for out-of-memory kills, which stands alone.
oom_chart="$REPO_ROOT/charts/oom-reporter"

# Kinds the upstream Kubernetes schema set does not carry, skipped by name so
# kubeconform never asks the schema host for them. A kind missing from this
# list fails with "could not find schema": add it here.
kubeconform_skip="apiextensions.k8s.io/v1/CustomResourceDefinition"
kubeconform_skip+=",actions-gateway.com/v2/PriorityClassAllowlist"
kubeconform_skip+=",cert-manager.io/v1/Certificate,cert-manager.io/v1/Issuer"
kubeconform_skip+=",monitoring.coreos.com/v1/ServiceMonitor"
kubeconform_skip+=",monitoring.googleapis.com/v1/PodMonitoring"

# kubeconform flags: -strict rejects unknown fields.
kubeconform_flags="-strict -summary -kubernetes-version $MANIFEST_K8S_VERSION -skip $kubeconform_skip"
[[ -n "$KUBECONFORM_CACHE" ]] && kubeconform_flags+=" -cache $KUBECONFORM_CACHE"

# The deploy/ trees are the ones an operator applies by hand. Which are
# kubeconformed, which are yamllint-only, which gate covers what kubeconform
# skips, and why deploy/monitoring/preview/ is excluded:
# docs/development/testing.md § Install-artifact validation.
yamllint_paths="charts/actions-gateway charts/actions-gateway-crds-v2 charts/oom-reporter cmd/agc/config cmd/gmc/config deploy/dogfood-metrics deploy/dogfood-oom-reporter deploy/dragonfly-core deploy/dragonfly-node deploy/gha-cache deploy/kata-ci deploy/node-profiles deploy/registry-mirror deploy/templates deploy/monitoring/prometheusrule.yaml"

# The shipped Grafana dashboards. Without this step a stray comma
# survives to whoever imports the file. jq is required-tier already.
#
# This step is a JSON syntax parse and nothing more: a panel query is a string,
# so `sum by ((((` satisfies it. The queries themselves are parsed by
# `make promql-check`, which needs no host tool.
dashboards="$REPO_ROOT/deploy/monitoring/grafana-dashboard-tenant.json
$REPO_ROOT/deploy/monitoring/grafana-dashboard-platform.json
$REPO_ROOT/deploy/monitoring/grafana-dashboard-budget.json
$REPO_ROOT/deploy/monitoring/grafana-dashboard-security.json"

# The plain-YAML controller-gen outputs (the CRDs under api/config/crd, the
# RBAC roles and webhook config under cmd/*/config/) and the two
# ValidatingAdmissionPolicies the GMC integration suite applies in envtest. No
# chart or overlay renders them, so they are schema-validated directly, as are
# the static deploy/kata-ci/ manifests.
# deploy/kata-ci/kata-values.yaml is a Helm *values* file for upstream's
# kata-deploy chart, not a Kubernetes manifest — yamllint covers it (via
# yamllint_paths above); kubeconform must not try to schema-check it.
standalone_manifests="cmd/agc/config/rbac/role.yaml
api/config/crd/actions-gateway.com_runnersets.yaml
api/config/crd/actions-gateway.com_runnertemplates.yaml
api/config/crd/actions-gateway.com_clusterrunnertemplates.yaml
api/config/crd/actions-gateway.com_actionsgateways.yaml
api/config/crd/actions-gateway.com_egressproxies.yaml
cmd/gmc/config/rbac/role.yaml
cmd/gmc/config/webhook/manifests.yaml
cmd/gmc/config/admission-policy/namespace-psa-guard.yaml
cmd/gmc/config/admission-policy/namespace-security-profile-guard.yaml
cmd/gmc/config/admission-policy/tenant-resource-guard.yaml
cmd/gmc/config/admission-policy/agc-workload-guard.yaml
cmd/gmc/config/admission-policy/priorityclass-allowlist-guard.yaml
cmd/gmc/config/admission-policy/scaleset-record-guard.yaml
deploy/kata-ci/runtimeclass.yaml
deploy/kata-ci/runner-pod.yaml
deploy/registry-mirror/base/namespace.yaml
deploy/registry-mirror/base/deployment.yaml
deploy/registry-mirror/base/service.yaml
deploy/registry-mirror/base/networkpolicy.yaml
deploy/registry-mirror/overlays/persistent/pvc.yaml
deploy/gha-cache/base/deployment.yaml
deploy/gha-cache/base/service.yaml
deploy/gha-cache/base/networkpolicy.yaml
deploy/gha-cache/components/persistent/pvc.yaml
deploy/dogfood-metrics/podmonitoring.yaml
deploy/dragonfly-core/namespace.yaml
deploy/dragonfly-core/scheduler.yaml
deploy/dragonfly-core/seed-client.yaml
deploy/dragonfly-core/networkpolicy.yaml
deploy/dragonfly-node/namespace.yaml
deploy/dragonfly-node/client.yaml
deploy/dragonfly-node/scheduler-from-nodes.yaml
deploy/node-profiles/rootless-buildkit/namespace.yaml
deploy/node-profiles/rootless-buildkit/daemonset.yaml
deploy/node-profiles/rootless-dind/namespace.yaml
deploy/node-profiles/rootless-dind/daemonset.yaml"

echo "==> yamllint (static manifests + chart metadata)"
# shellcheck disable=SC2086  # path and flag lists word-split intentionally
yamllint --strict -c "$REPO_ROOT/.yamllint.yaml" $yamllint_paths

echo "==> jq: shipped Grafana dashboards parse as JSON (Q827; their queries are make promql-check)"
while IFS= read -r dashboard; do
	jq empty "$dashboard"
done <<<"$dashboards"

echo "==> kubeconform: controller-gen manifests (codegen substrate; k8s $MANIFEST_K8S_VERSION)"
# shellcheck disable=SC2086
kubeconform $kubeconform_flags $standalone_manifests

echo "==> helm lint + kubeconform: actions-gateway-crds-v2 (opt-in v2 CRD chart)"
helm lint "$crds_v2_chart"
# Validated from a file, not stdin: kubeconform v0.8.0 reading this ~4.7 MB
# render from stdin with its default 4 workers corrupts a ~1.9 MB CRD and fails
# at a different line each run, while the same bytes pass read from a file.
crds_v2_render_dir="$(mktemp -d)"
trap 'rm -rf "$crds_v2_render_dir"' EXIT
helm template ag-crds-v2 "$crds_v2_chart" >"$crds_v2_render_dir/crds-v2.yaml"
# shellcheck disable=SC2086
kubeconform $kubeconform_flags "$crds_v2_render_dir/crds-v2.yaml"

echo "==> helm lint + kubeconform: deploy/dragonfly-core/ca-chart (Q539 proxy CA)"
helm lint "$REPO_ROOT/deploy/dragonfly-core/ca-chart"
helm template dragonfly-proxy-ca "$REPO_ROOT/deploy/dragonfly-core/ca-chart" >"$crds_v2_render_dir/dragonfly-ca.yaml"
# shellcheck disable=SC2086
kubeconform $kubeconform_flags "$crds_v2_render_dir/dragonfly-ca.yaml"

echo "==> helm lint + kubeconform: oom-reporter"
helm lint "$oom_chart" "${OOM_REPORTER_RENDER_ARGS[@]}"
oom_renders=(
	"--set controller.placement=Taints"
	"--set networkPolicy.enabled=false"
	"--set networkPolicy.apiServerCIDRs={192.0.2.1/32}"
	"--set namespaces=null --set allNamespaces=true"
	"--set image.digest= --set allowFloatingImageTags=true"
	"--set agent.nodeSelector=null --set controller.nodeSelector=null"
)
for extra in "" "${oom_renders[@]}"; do
	# shellcheck disable=SC2086
	helm template oom "$oom_chart" "${OOM_REPORTER_RENDER_ARGS[@]}" $extra \
		| kubeconform $kubeconform_flags
done

echo "==> helm template: oom-reporter refuses what its grants and placement rest on"
oom_refuses() {
	local want="$1" out
	shift
	if out="$(helm template oom "$oom_chart" "$@" 2>&1)"; then
		echo "ERROR: oom-reporter rendered with $*" >&2
		exit 1
	elif ! grep -q -- "$want" <<<"$out"; then
		echo "ERROR: oom-reporter's render with $* failed, and not with '$want':" >&2
		echo "$out" >&2
		exit 1
	fi
}
oom_refuses "image must be pinned by digest" --set "namespaces={team-a}"
oom_refuses "set namespaces to those" --set-string "image.digest=$POLARIS_RENDER_DIGEST"
oom_refuses "not both" "${OOM_REPORTER_RENDER_ARGS[@]}" --set allNamespaces=true
oom_refuses "must be empty under controller.placement=Taints" "${OOM_REPORTER_RENDER_ARGS[@]}" \
	--set controller.placement=Taints --set "controller.tolerations[0].operator=Exists"
# A label a kubelet may set on its own node keeps nothing off it.
oom_refuses "nodeLabel" "${OOM_REPORTER_RENDER_ARGS[@]}" --set controller.nodeLabel.key=example.com/platform
oom_refuses "namespaces holds the release's own" "${OOM_REPORTER_RENDER_ARGS[@]}" --namespace team-a --set "namespaces={team-a}"
oom_refuses "names no port" "${OOM_REPORTER_RENDER_ARGS[@]}" --set networkPolicy.apiServerPorts=null
oom_refuses "networkpolicy" "${OOM_REPORTER_RENDER_ARGS[@]}" --set networkpolicy.enabled=true
oom_refuses "podsRoot" "${OOM_REPORTER_RENDER_ARGS[@]}" --set agent.podsRoot=

echo "==> helm template: oom-reporter's policies name the accounts its grants do, however long the names"
oom_render="$(helm template "a-release-of-forty-seven-characters-in-all-12345" "$oom_chart" \
	--namespace oom-render-ns "${OOM_REPORTER_RENDER_ARGS[@]}")"
oom_accounts="$(awk '/^kind:/ { k = $2 } k == "ServiceAccount" && /^  name:/ { print "system:serviceaccount:oom-render-ns:" $2 }' <<<"$oom_render" | sort -u)"
oom_named="$(grep -oE "system:serviceaccount:[A-Za-z0-9_.:-]+" <<<"$oom_render" | sort -u)"
oom_bound="$(awk '/^kind:/ { k = $2 } k == "RoleBinding" && /^    name:/ { print "system:serviceaccount:oom-render-ns:" $2 }' <<<"$oom_render" | sort -u)"
if [[ "$(wc -l <<<"$oom_accounts")" -ne 2 || "$oom_named" != "$oom_accounts" || "$oom_bound" != "$oom_accounts" ]]; then
	printf "ERROR: oom-reporter's accounts, its policies' and its bindings' differ:\n%s\n--\n%s\n--\n%s\n" \
		"$oom_accounts" "$oom_named" "$oom_bound" >&2
	exit 1
fi
if grep -q "helm.sh/resource-policy" <<<"$oom_render"; then
	echo "ERROR: an oom-reporter object survives uninstall; a binding that does keeps its policy in force" >&2
	exit 1
fi

echo "==> helm lint (digest-pinned: default values must not render — checked next)"
helm lint "$chart" "${RENDER_DIGEST_ARGS[@]}"

echo "==> helm template: default values must FAIL closed (gmc.image digest unpinned; Q96)"
if out="$(helm template ag "$chart" 2>&1)"; then
	echo "ERROR: chart rendered with default values — gmc.image digest pinning regressed to fail-open" >&2
	exit 1
elif ! grep -q "gmc.image must be pinned by digest" <<<"$out"; then
	echo "ERROR: default-values render failed, but not with the digest-pinning rejection:" >&2
	echo "$out" >&2
	exit 1
fi

# Every image (gmc/agc/proxy/wrapper) must fail closed at render, not just
# gmc. Pin the other three and assert the fourth is rejected with its own
# per-image message, so an unpinned agc/proxy/wrapper can never regress to
# fail-open (crash-looping the GMC later instead of failing the render).
echo "==> helm template: each image digest must FAIL closed when unpinned (Q307)"
for img in gmc agc proxy wrapper; do
	pins=()
	for other in gmc agc proxy wrapper; do
		[[ "$other" == "$img" ]] && continue
		pins+=(--set-string "$other.image.digest=$POLARIS_RENDER_DIGEST")
	done
	if out="$(helm template ag "$chart" "${pins[@]}" 2>&1)"; then
		echo "ERROR: chart rendered with $img.image.digest empty — $img digest pinning regressed to fail-open" >&2
		exit 1
	elif ! grep -q "$img.image must be pinned by digest" <<<"$out"; then
		echo "ERROR: $img.image-unpinned render failed, but not with the digest-pinning rejection:" >&2
		echo "$out" >&2
		exit 1
	fi
done

# What publish.yml's chart step does to the chart it packages. The render takes
# no digest, so it proves the published chart installs without one, and it fails
# if the chart gains an image the release does not bake.
echo "==> helm template: the charts with their digests baked must render with none passed"
baked_dir="$crds_v2_render_dir/baked"
mkdir "$baked_dir" && cp -R "$chart" "$baked_dir/chart"
pins=()
for img in gmc agc proxy wrapper; do
	pins+=("$img.image.digest=$POLARIS_RENDER_DIGEST")
done
scripts/release/bake-chart-digests.sh "$baked_dir/chart" "${pins[@]}"
baked="$(helm template ag "$baked_dir/chart")"
for img in gmc agc proxy wrapper; do
	if ! grep -qF "ghcr.io/actions-gateway/$img@$POLARIS_RENDER_DIGEST" <<<"$baked"; then
		echo "ERROR: the baked chart does not render $img at the digest written into it" >&2
		exit 1
	fi
done
cp -R "$oom_chart" "$baked_dir/oom-chart"
scripts/release/bake-chart-digests.sh "$baked_dir/oom-chart" "image.digest=$POLARIS_RENDER_DIGEST"
baked="$(helm template oom "$baked_dir/oom-chart" --set "namespaces={team-a}")"
if ! grep -qF "ghcr.io/actions-gateway/oomreporter@$POLARIS_RENDER_DIGEST" <<<"$baked"; then
	echo "ERROR: the baked oom-reporter chart does not render its image at the digest written into it" >&2
	exit 1
fi

echo "==> kubeconform: Helm chart render (digest-pinned defaults)"
# shellcheck disable=SC2086
helm template ag "$chart" "${RENDER_DIGEST_ARGS[@]}" \
	| kubeconform $kubeconform_flags

echo "==> kubeconform: Helm chart render (dev/test opt-out: allowFloatingImageTags=true)"
# shellcheck disable=SC2086
helm template ag "$chart" --set allowFloatingImageTags=true \
	| kubeconform $kubeconform_flags

echo "==> kubeconform: Helm chart render (all optional features: ServiceMonitor + self-signed cert)"
# shellcheck disable=SC2086
helm template ag "$chart" "${RENDER_DIGEST_ARGS[@]}" \
	--set metrics.serviceMonitor.enabled=true --set certManager.enabled=false \
	| kubeconform $kubeconform_flags

echo "==> kubeconform: Helm chart render (cert-manager-verified metrics scrape: ServiceMonitor + metrics.tls.certManager)"
# shellcheck disable=SC2086
helm template ag "$chart" "${RENDER_DIGEST_ARGS[@]}" \
	--set metrics.serviceMonitor.enabled=true \
	| kubeconform $kubeconform_flags

echo "==> helm template: admission-policy matchConditions bind to the install-specific GMC ServiceAccount (Q127)"
# The namespace-psa-guard and tenant-resource-guard policies gate the GMC
# ServiceAccount by username (system:serviceaccount:<ns>:<name>). That identity
# MUST track the install (.Release.Namespace + the serviceAccountName helper),
# never a hardcoded gmc-system identity — a GMC installed elsewhere would
# otherwise be silently exempt from its own confinement policies. Render under a
# non-default namespace and assert the rendered username follows it, and that the
# referenced ServiceAccount is actually one the chart creates.
psa_render_ns="psa-guard-render-ns"
psa_render="$(helm template ag "$chart" --namespace "$psa_render_ns" \
	"${RENDER_DIGEST_ARGS[@]}")"
if ! grep -q "system:serviceaccount:${psa_render_ns}:" <<<"$psa_render"; then
	echo "ERROR: admission-policy matchCondition username is not bound to the install namespace ($psa_render_ns); the GMC SA identity appears hardcoded" >&2
	exit 1
fi
if grep -q "system:serviceaccount:gmc-system:" <<<"$psa_render"; then
	echo "ERROR: admission-policy matchCondition still references the default gmc-system namespace under a custom --namespace install — username is not parameterized" >&2
	exit 1
fi
psa_sa_ref="$(grep -oE "system:serviceaccount:${psa_render_ns}:[A-Za-z0-9_.-]+" <<<"$psa_render" | head -1)"
psa_sa_name="${psa_sa_ref##*:}"
if ! awk -v want="$psa_sa_name" '/^kind:/{k=$2} k=="ServiceAccount" && $1=="name:"{if($2==want)f=1} END{exit f?0:1}' <<<"$psa_render"; then
	echo "ERROR: admission policies reference ServiceAccount '$psa_sa_name' but the chart renders no such ServiceAccount" >&2
	exit 1
fi
echo "OK: admission-policy matchConditions bind to the rendered GMC ServiceAccount ($psa_sa_ref)"

echo "==> helm template: allowProjectedTokens changes only agc-workload-guard's token clause (Q1483)"
# The opt-out reopens a route, so it must flip the one variable and nothing else.
agc_guard_render() {
	helm template ag "$chart" "${RENDER_DIGEST_ARGS[@]}" \
		--show-only templates/agc-workload-guard.yaml "$@"
}
agc_guard_off="$(agc_guard_render)"
agc_guard_on="$(agc_guard_render --set admissionPolicy.agcWorkloadGuard.allowProjectedTokens=true)"
agc_guard_changed="$(diff <(printf '%s\n' "$agc_guard_off") <(printf '%s\n' "$agc_guard_on") | grep '^[<>]' || true)"
agc_guard_want=$'<       expression: "false"\n>       expression: "true"'
if [[ "$agc_guard_changed" != "$agc_guard_want" ]]; then
	echo "ERROR: allowProjectedTokens=true must change the allowProjectedTokens variable and nothing else; the changed lines were:" >&2
	printf '%s\n' "$agc_guard_changed" >&2
	exit 1
fi
if ! grep -q 'expression: "false"' < <(grep -A1 -- '- name: allowProjectedTokens' <<<"$agc_guard_off"); then
	echo "ERROR: agc-workload-guard does not render allowProjectedTokens as \"false\" by default" >&2
	exit 1
fi
echo "OK: allowProjectedTokens defaults to false and changes only its own variable"

echo "==> helm template: no ValidatingAdmissionPolicyBinding survives uninstall"
# Bindings must never carry helm.sh/resource-policy: keep. A retained binding
# keeps the guard enforcing after `helm uninstall` and makes
# admissionPolicy.enabled=false a silent no-op. There is deliberately NO
# matching assertion on the policies. Why, for both:
# docs/development/testing.md § "Install-artifact validation" and
# docs/development/kubernetes-conventions.md § "ValidatingAdmissionPolicy
# `paramKind`: never a core type".
# Reuses $psa_render — retention annotations do not vary with --namespace.
# Line-oriented, not a multi-character RS: BSD awk (the macOS default) supports
# only a single-character record separator, so `RS = "\n---\n"` silently never
# splits there and every document folds into one record.
policy_retention="$(awk '
	function flush() {
		if (kind != "") { printf "%s\t%s\t%d\n", kind, name, keep }
		kind = ""; name = ""; keep = 0
	}
	/^---[[:space:]]*$/ { flush(); next }
	# Skip YAML comments: the templates explain this very annotation in prose, and
	# a comment mentioning it must not read as the annotation being set.
	/^[[:space:]]*#/ { next }
	/^kind: / { kind = substr($0, 7) }
	name == "" && /^  name: / { name = substr($0, 9) }
	/^[[:space:]]+helm\.sh\/resource-policy:[[:space:]]*keep[[:space:]]*$/ { keep = 1 }
	END { flush() }
' <<<"$psa_render")"

retention_violations=0
while IFS=$'\t' read -r kind name keep; do
	[[ -n "$kind" ]] || continue
	if [[ "$kind" == "ValidatingAdmissionPolicyBinding" && "$keep" == 1 ]]; then
		echo "ERROR: ValidatingAdmissionPolicyBinding '$name' carries helm.sh/resource-policy: keep." >&2
		echo "       Bindings are what make a policy enforce; retaining one leaves the guard active after" >&2
		echo "       uninstall and makes admissionPolicy.enabled=false a silent no-op." >&2
		retention_violations=$((retention_violations + 1))
	fi
done <<<"$policy_retention"

if ((retention_violations > 0)); then
	exit 1
fi
if ! grep -q $'^ValidatingAdmissionPolicyBinding\t' <<<"$policy_retention"; then
	echo "ERROR: the render contains no ValidatingAdmissionPolicyBinding — this check is no longer" >&2
	echo "       exercising anything; update it alongside whatever replaced the bindings." >&2
	exit 1
fi
echo "OK: no admission-policy binding survives uninstall"

echo "==> helm template: the GMC pod keeps off worker nodes by default, and the opt-out removes it"
# The term and the GMC flag both ship on; controllerWorkerSeparation=none drops both.
# A custom affinity composes with the term rather than replacing it.
separation_render() {
	helm template ag "$chart" "${RENDER_DIGEST_ARGS[@]}" -s templates/deployment.yaml "$@"
}
separation_term_lines() {
	# The term's two distinctive lines: its worker selector and its all-namespaces scope.
	# Its hostname topologyKey is not counted: the GMC's spread constraint has one too.
	grep -cE '^ +(app\.kubernetes\.io/component: runner|namespaceSelector: \{\})$' <<<"$1" || true
}
sep_default="$(separation_render)"
if [[ "$(separation_term_lines "$sep_default")" != 2 ]] ||
	! grep -q -- '--controller-worker-separation=required' <<<"$sep_default"; then
	echo "ERROR: the default render lacks the GMC's worker anti-affinity term or --controller-worker-separation=required" >&2
	exit 1
fi
sep_custom="$(separation_render --set-json 'affinity={"podAntiAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":[{"labelSelector":{"matchLabels":{"probe":"custom"}},"topologyKey":"topology.kubernetes.io/zone"}]}}')"
if [[ "$(separation_term_lines "$sep_custom")" != 2 ]] || ! grep -q 'probe: custom' <<<"$sep_custom"; then
	echo "ERROR: a custom affinity dropped the worker anti-affinity term, or the term dropped the custom one" >&2
	exit 1
fi
sep_none="$(separation_render --set controllerWorkerSeparation=none)"
if [[ "$(separation_term_lines "$sep_none")" != 0 ]] ||
	! grep -q -- '--controller-worker-separation=none' <<<"$sep_none"; then
	echo "ERROR: controllerWorkerSeparation=none still renders the worker anti-affinity term, or does not pass none to the GMC" >&2
	exit 1
fi
echo "OK: worker separation renders by default, composes with a custom affinity, and turns off"

echo "==> helm template: the loop liveness check is on by default, and the opt-out reaches the GMC"
# null stands for an upgrade with --reuse-values from a chart that lacked the value.
for liveness_value in true null false; do
	liveness_render="$(separation_render --set "loopLivenessCheck=$liveness_value")"
	liveness_arg="$(grep -oE -- '--loop-liveness-check.*' <<<"$liveness_render" || true)"
	liveness_want=""
	[[ "$liveness_value" == false ]] && liveness_want="--loop-liveness-check=false"
	if [[ "$liveness_arg" != "$liveness_want" ]]; then
		echo "ERROR: loopLivenessCheck=$liveness_value passes '$liveness_arg' to the GMC, want '$liveness_want'" >&2
		exit 1
	fi
done
if grep -q -- '--loop-liveness-check' <<<"$sep_default"; then
	echo "ERROR: the default render passes --loop-liveness-check, so the check may not be on by default" >&2
	exit 1
fi
echo "OK: the loop liveness check turns off only on an explicit false"

echo "==> helm template: the controllers get a non-preempting PriorityClass by default (Q1351)"
# The chart creates the class and names it on the GMC; a platform class replaces it,
# and create=false with no name passes nothing.
cp_render() {
	helm template ag "$chart" "${RENDER_DIGEST_ARGS[@]}" "$@"
}
cp_default="$(cp_render)"
if ! grep -q -- '--control-plane-priority-class=gmc-control-plane' <<<"$cp_default" ||
	! grep -qx 'preemptionPolicy: Never' <<<"$cp_default" ||
	! grep -qx 'value: 1000000000' <<<"$cp_default"; then
	echo "ERROR: the default render lacks the gmc-control-plane PriorityClass (preemptionPolicy: Never, value 1000000000) or the GMC flag naming it" >&2
	exit 1
fi
cp_platform="$(cp_render --set controlPlanePriorityClass.name=platform-cp)"
if ! grep -q -- '--control-plane-priority-class=platform-cp' <<<"$cp_platform" ||
	grep -q '^kind: PriorityClass$' <<<"$cp_platform"; then
	echo "ERROR: controlPlanePriorityClass.name did not replace the chart's class, or the chart still created one" >&2
	exit 1
fi
cp_off="$(cp_render --set controlPlanePriorityClass.create=false)"
if grep -q -- '--control-plane-priority-class' <<<"$cp_off" || grep -q '^kind: PriorityClass$' <<<"$cp_off"; then
	echo "ERROR: controlPlanePriorityClass.create=false still renders a class or passes the GMC flag" >&2
	exit 1
fi
echo "OK: the control-plane PriorityClass renders by default, yields to a platform class, and turns off"

echo "==> helm template: hostname allowlists admit GitHub's published storage accounts unless the wildcard is asked for"
blob_render() {
	helm template ag "$chart" "${RENDER_DIGEST_ARGS[@]}" -s templates/deployment.yaml "$@"
}
blob_args() {
	grep -oE -- '--(github-blob-egress|additional-github-blob-hosts)=.*' <<<"$1" || true
}
blob_host=productionresultssa999.blob.core.windows.net
blob_default="$(blob_args "$(blob_render)")"
blob_wildcard="$(blob_args "$(blob_render --set githubBlobEgress=Wildcard)")"
blob_extra="$(blob_args "$(blob_render --set "additionalGithubBlobHosts={$blob_host}")")"
if [[ "$blob_default" != "--github-blob-egress=Published" ]] ||
	[[ "$blob_wildcard" != "--github-blob-egress=Wildcard" ]] ||
	[[ "$blob_extra" != "--github-blob-egress=Published"$'\n'"--additional-github-blob-hosts=$blob_host" ]]; then
	echo "ERROR: the storage account flags rendered as:" >&2
	printf '  default: %s\n  Wildcard: %s\n  additional host: %s\n' "$blob_default" "$blob_wildcard" "$blob_extra" >&2
	exit 1
fi
# Each refusal must come from the values schema naming the key, not from an unrelated render failure.
for blob_bad in 'githubBlobEgress=wildcard' 'additionalGithubBlobHosts={*.blob.core.windows.net}'; do
	if blob_err="$(blob_render --set "$blob_bad" 2>&1)" || ! grep -q "${blob_bad%%=*}" <<<"$blob_err"; then
		echo "ERROR: --set '$blob_bad' was not refused by the values schema:" >&2
		tail -n 5 <<<"$blob_err" >&2
		exit 1
	fi
done
echo "OK: the storage wildcard renders only when asked for by name"

echo "OK: install artifact validates"
