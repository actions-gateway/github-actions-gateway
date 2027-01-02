#!/usr/bin/env bash
# kata-plain-check-test.sh — unit tests for kata-plain-check.sh: a Kata guest of
# the template's shape passes, and each property alone turns it red.
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
CHECK="${REPO_ROOT}/scripts/dogfood/kata-plain-check.sh"
SCRATCH="${REPO_ROOT}/tmp/kata-plain-check-test.$$"
trap 'rm -rf "${SCRATCH}"' EXIT
mkdir -p "${SCRATCH}/bin" "${SCRATCH}/proc"

KATA_CMDLINE="quiet panic=1 systemd.unit=kata-containers.target"
NODE_CMDLINE="BOOT_IMAGE=/vmlinuz-7.0.0 root=PARTUUID=82c34c52 ro console=tty1"

fails=0
# expect NAME WANT_RC FRAGMENT CMDLINE UID VCPUS DOCKER_HOST
expect() {
	local name="$1" want="$2" fragment="$3" out rc=0
	printf '%s\n' "$4" >"${SCRATCH}/proc/cmdline"
	printf '#!/bin/sh\necho %s\n' "$5" >"${SCRATCH}/bin/id"
	printf '#!/bin/sh\necho %s\n' "$6" >"${SCRATCH}/bin/nproc"
	chmod +x "${SCRATCH}/bin/id" "${SCRATCH}/bin/nproc"
	out="$(PATH="${SCRATCH}/bin:${PATH}" PROC_DIR="${SCRATCH}/proc" \
		DOCKER_SOCK="${SCRATCH}/no-such.sock" DOCKER_HOST="$7" bash "${CHECK}" 2>&1)" || rc=$?
	if ((rc == want)) && [[ "${out}" == *"${fragment}"* ]]; then
		printf 'ok   %s\n' "${name}"
	else
		printf 'FAIL %s: rc=%s, want %s and "%s" in: %s\n' "${name}" "${rc}" "${want}" "${fragment}" "${out}" >&2
		fails=$((fails + 1))
	fi
}

expect "the template's shape passes" 0 "ok   the kernel is a Kata guest's" "${KATA_CMDLINE}" 1001 3 ""
expect "a node's kernel fails" 1 "FAIL the kernel is a Kata guest's" "${NODE_CMDLINE}" 1001 3 ""
expect "a root runner fails" 1 "FAIL the runner is not root" "${KATA_CMDLINE}" 0 3 ""
expect "an unsized guest fails" 1 "FAIL the guest has at least 3 vCPUs" "${KATA_CMDLINE}" 1001 1 ""
expect "a smaller CPU limit fails" 1 "FAIL the guest has at least 3 vCPUs" "${KATA_CMDLINE}" 1001 2 ""
expect "an offered daemon fails" 1 "FAIL no Docker daemon is offered" "${KATA_CMDLINE}" 1001 3 "tcp://localhost:2375"

((fails == 0)) || {
	printf '%d kata-plain-check assertion(s) failed\n' "${fails}" >&2
	exit 1
}
