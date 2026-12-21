#!/usr/bin/env bash
# autoscaler-cluster.sh — stand up a kind cluster running a REAL upstream
# cluster-autoscaler against fake kwok nodes, for `make test-autoscaler`.
# Idempotent: safe to re-run. What the gate catches and how its pins move:
# docs/development/testing.md § "The live-autoscaler drift gate".
#
# Environment:
#   AUTOSCALER_CLUSTER  — kind cluster name (default: gag-autoscaler)
#   KIND_NODE_IMAGE     — pin the node image (optional; leave UNSET here, so
#                         the cluster's Kubernetes minor is kind's default,
#                         which CA_VERSION's minor below has to match)
#   CA_VERSION          — cluster-autoscaler image tag (default below)
#   KWOK_VERSION        — kwok release providing the fake kubelet (default below)
#
# Tear down with `make autoscaler-cluster-delete`.

set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
cd "$REPO_ROOT"

AUTOSCALER_CLUSTER=${AUTOSCALER_CLUSTER:-gag-autoscaler}
# Keep CA_VERSION on the same Kubernetes minor as the node image. The minor
# moves by hand with the kind bump and updatecli moves the patch:
# docs/development/testing.md § "Its cadence: the version bump, not a clock".
# Keep the assignment on one line in this exact shape:
# updatecli.d/cluster-autoscaler.yaml matches it by regex.
CA_VERSION=${CA_VERSION:-v1.36.2}
KWOK_VERSION=${KWOK_VERSION:-v0.8.0}

KUBE_CONTEXT="kind-${AUTOSCALER_CLUSTER}"
KWOK_BASE="https://github.com/kubernetes-sigs/kwok/releases/download/${KWOK_VERSION}"

# kubectl_ctx pins every call to this script's own cluster. Parallel sessions
# share the ambient kubectl context, and an unpinned `kubectl apply` of a
# cluster-autoscaler with node create/delete rights is not a mistake worth
# leaving reachable.
kubectl_ctx() {
	kubectl --context "${KUBE_CONTEXT}" "$@"
}

create_cluster() {
	if grep -qx "${AUTOSCALER_CLUSTER}" < <(kind get clusters 2>/dev/null); then
		echo "==> kind cluster ${AUTOSCALER_CLUSTER} already exists"
		return 0
	fi
	local create_args=(create cluster --name "${AUTOSCALER_CLUSTER}" --wait 120s)
	if [[ -n "${KIND_NODE_IMAGE:-}" ]]; then
		echo "==> using pinned node image ${KIND_NODE_IMAGE}"
		create_args+=(--image "${KIND_NODE_IMAGE}")
	fi
	echo "==> creating kind cluster ${AUTOSCALER_CLUSTER}"
	kind "${create_args[@]}"
}

install_kwok() {
	echo "==> installing kwok ${KWOK_VERSION}"
	kubectl_ctx apply -f "${KWOK_BASE}/kwok.yaml"
	# The fast stages are what make a created Node reach Ready (and a pod placed on
	# it reach Running) without a kubelet. Without them CA's scale-up succeeds and
	# then times out waiting for a node that never registers.
	kubectl_ctx apply -f "${KWOK_BASE}/stage-fast.yaml"
	kubectl_ctx -n kube-system rollout status deploy/kwok-controller --timeout=180s
}

install_autoscaler() {
	echo "==> installing cluster-autoscaler ${CA_VERSION} (kwok provider)"
	kubectl_ctx apply -f test/autoscaler/kwok-provider.yaml
	# awk, not sed: the image ref contains '/' and ':' and the style guide keeps
	# variable substitution out of sed's delimiter/metacharacter minefield.
	awk -v tag="${CA_VERSION}" '{ gsub(/CA_VERSION/, tag); print }' \
		test/autoscaler/cluster-autoscaler.yaml | kubectl_ctx apply -f -
	kubectl_ctx -n kube-system rollout status deploy/cluster-autoscaler --timeout=180s
}

# wait_for_autoscaler_loop blocks until cluster-autoscaler has completed a full
# evaluation, which is the first moment its events can be trusted to be absent
# rather than merely not-yet-emitted. It reads the status ConfigMap CA maintains,
# because a Ready Deployment only means the process started — it has not
# necessarily loaded the kwok provider config or seen a node group yet, and a test
# that raced that would read "no declination" from a cluster that had not looked.
wait_for_autoscaler_loop() {
	local deadline=$((SECONDS + 120))
	echo "==> waiting for cluster-autoscaler's first evaluation"
	while ((SECONDS < deadline)); do
		if grep -q 'standard' < <(kubectl_ctx -n kube-system get configmap cluster-autoscaler-status \
			-o jsonpath='{.data}' 2>/dev/null); then
			echo "==> cluster-autoscaler is evaluating node groups"
			return 0
		fi
		sleep 5
	done
	echo "error: cluster-autoscaler never reported a node group; dumping diagnostics" >&2
	kubectl_ctx -n kube-system get configmap cluster-autoscaler-status -o yaml || true
	kubectl_ctx -n kube-system logs deploy/cluster-autoscaler --tail=100 || true
	return 1
}

main() {
	create_cluster
	install_kwok
	install_autoscaler
	wait_for_autoscaler_loop
	echo
	echo "==> ready. Run the live matcher test with:"
	echo "      make test-autoscaler"
}

main "$@"
