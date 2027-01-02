#!/usr/bin/env bash
# kata-plain-check.sh — assert, from inside a job, that the worker is the shape
# the kata-plain library template promises: a Kata guest sized by the CPU limit,
# a non-root runner, and no Docker daemon. Run by .github/workflows/kata-plain.yml.
#
# Usage:
#   scripts/dogfood/kata-plain-check.sh
set -euo pipefail
shopt -s inherit_errexit

PROC_DIR="${PROC_DIR:-/proc}"
DOCKER_SOCK="${DOCKER_SOCK:-/var/run/docker.sock}"

# The entry's CPU limit (deploy/templates/kata-plain/template.yaml) plus the one
# vCPU Kata gives every guest (default_vcpus, 3.32.0).
MIN_VCPUS=3

fails=0
check() {
	local what="$1" ok="$2" got="$3"
	if ((ok)); then
		printf 'ok   %s (%s)\n' "${what}" "${got}"
	else
		printf 'FAIL %s (%s)\n' "${what}" "${got}" >&2
		fails=$((fails + 1))
	fi
}

main() {
	local cmdline uid vcpus daemon
	cmdline="$(<"${PROC_DIR}/cmdline")"
	uid="$(id -u)"
	vcpus="$(nproc)"
	daemon="${DOCKER_HOST:-}"
	[[ -S "${DOCKER_SOCK}" ]] && daemon+=" ${DOCKER_SOCK}"

	# Kata boots its guest into this systemd target (3.32.0); a node's kernel
	# command line does not name it.
	check "the kernel is a Kata guest's" \
		"$([[ "${cmdline}" == *systemd.unit=kata-containers.target* ]] && echo 1 || echo 0)" \
		"$(uname -r)"
	check "the runner is not root" "$((uid != 0))" "uid ${uid}"
	check "the guest has at least ${MIN_VCPUS} vCPUs" "$((vcpus >= MIN_VCPUS))" "${vcpus}"
	check "no Docker daemon is offered" "$([[ -z "${daemon}" ]] && echo 1 || echo 0)" "${daemon:-none}"

	((fails == 0)) || {
		printf '%d check(s) failed: this job did not run on the kata-plain shape.\n' "${fails}" >&2
		exit 1
	}
}

main "$@"
