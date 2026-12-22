#!/usr/bin/env bash
#
# Every `scmid:` in updatecli.d/*.yaml names an scm that manifest defines.
# updatecli refuses to load a manifest that breaks this (v0.118.0: `scm id "x"
# doesn't exist`), runs the others, and exits 1.
# Runs under `make check` (via `make scripts-test`) and the CI scripts job.
set -euo pipefail
shopt -s inherit_errexit

cd "$(git rev-parse --show-toplevel)"

WORK="tmp/updatecli-manifests-test.$$"
mkdir -p "$WORK"
trap 'rm -rf "$WORK"' EXIT INT TERM

fails=0

pass() { printf 'ok   %s\n' "$1"; }
fail() {
	printf 'FAIL %s: %s\n' "$1" "$2" >&2
	fails=$((fails + 1))
}

# undefined_scms FILE — print each undefined scm id FILE uses, one per line.
# Exits 2 when FILE uses none, since every manifest here opens a PR through one.
undefined_scms() {
	awk '
		/^[^[:space:]#]/ { in_scms = ($1 == "scms:") }
		in_scms && /^  [^[:space:]#]/ { id = $1; sub(/:$/, "", id); defined[id] = 1 }
		$1 == "scmid:" { used[$2] = 1; n++ }
		END {
			if (!n) exit 2
			for (id in used) if (!(id in defined)) print id
		}
	' "$1"
}

shopt -s nullglob
manifests=(updatecli.d/*.yaml)
if ((${#manifests[@]} == 0)); then
	fail manifests 'updatecli.d/ holds no *.yaml, so nothing was checked'
fi
for manifest in "${manifests[@]}"; do
	if ! missing="$(undefined_scms "$manifest")"; then
		fail "$manifest" 'no scmid: found, so the check read nothing'
	elif [[ -n "$missing" ]]; then
		fail "$manifest" "scmid names an scm it does not define: ${missing//$'\n'/, }"
	else
		pass "$manifest"
	fi
done

# The check must be able to fail: break one id in a copy.
awk '!done && $1 == "scmid:" { sub(/scmid: .*/, "scmid: nosuch"); done = 1 } { print }' \
	updatecli.d/envtest.yaml >"$WORK/broken.yaml"
if [[ "$(undefined_scms "$WORK/broken.yaml")" == nosuch ]]; then
	pass 'an undefined scm id is reported'
else
	fail 'broken copy' 'an undefined scm id went unreported'
fi

if ((fails)); then
	printf '\n%d test(s) failed\n' "$fails" >&2
	exit 1
fi
printf '\nall updatecli manifest tests passed\n'
