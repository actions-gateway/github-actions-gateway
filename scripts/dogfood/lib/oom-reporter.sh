# Installs the oom-reporter chart on the dogfood cluster. Source, don't execute:
#
#   REPO_ROOT="$(git rev-parse --show-toplevel)"
#   # shellcheck source=scripts/lib/common.sh
#   source "$REPO_ROOT/scripts/lib/common.sh"
#   # shellcheck source=scripts/dogfood/lib/oom-reporter.sh
#   source "$REPO_ROOT/scripts/dogfood/lib/oom-reporter.sh"
#
# Sourced by scripts/dogfood/setup.sh, which every release gate runs, and by
# scripts/dogfood/ops.sh (oom-reporter-install). Callers must set REPO_ROOT,
# have `set -euo pipefail` active, and point kubectl at the dogfood cluster
# first: the function runs against the active context, so gate it with
# gke_get_credentials_and_verify.
# shellcheck shell=bash

# A released chart and that release's oomreporter image, moved together and by
# hand: the digest is the one the release's notes list (docs/releases/).
OOM_REPORTER_VERSION="${OOM_REPORTER_VERSION:-2.1.0}"
OOM_REPORTER_DIGEST="${OOM_REPORTER_DIGEST:-sha256:898ac2ea02a357d5e9e2cc0723ac325a709302e1e01a3bfae139da98d16a6270}"
OOM_REPORTER_CHART="oci://ghcr.io/actions-gateway/charts/oom-reporter"
OOM_REPORTER_NAMESPACE="oom-reporter"

# oom_reporter_install — install or upgrade the chart with the values in
# deploy/dogfood-oom-reporter. The tenant namespace those values name must
# exist. With nodes up it waits for every pod and takes a failed change back;
# at rest nothing can become ready, so it applies the objects and returns.
oom_reporter_install() {
	require_cmd helm "https://helm.sh/docs/intro/install/"

	echo "Installing oom-reporter ${OOM_REPORTER_VERSION} via Helm..."
	kubectl create namespace "${OOM_REPORTER_NAMESPACE}" --dry-run=client -o yaml \
		| kubectl apply -f -
	# The agent's hostPath needs the privileged level.
	kubectl label namespace "${OOM_REPORTER_NAMESPACE}" \
		pod-security.kubernetes.io/enforce=privileged --overwrite

	local nodes wait_args=(--rollback-on-failure --timeout 5m)
	nodes="$(kubectl get nodes -o name)"
	if [[ -z "${nodes}" ]]; then
		echo "  No nodes are up: applying without waiting. The agents and the controller"
		echo "  start with the next scale-up, and nothing has been seen running."
		wait_args=()
	fi

	if ! helm upgrade --install oom-reporter "${OOM_REPORTER_CHART}" \
		--version "${OOM_REPORTER_VERSION}" \
		--namespace "${OOM_REPORTER_NAMESPACE}" \
		--values "${REPO_ROOT}/deploy/dogfood-oom-reporter/values.yaml" \
		--set "image.digest=${OOM_REPORTER_DIGEST}" \
		"${wait_args[@]}"; then
		echo "oom-reporter did not install. Helm makes its admission policies last, so a" >&2
		echo "first install that failed without a rollback can leave its grants without" >&2
		echo "them: check 'helm status oom-reporter -n ${OOM_REPORTER_NAMESPACE}', and" >&2
		echo "uninstall a release that reads failed." >&2
		return 1
	fi
}
