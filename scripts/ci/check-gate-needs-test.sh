#!/usr/bin/env bash
#
# Unit tests for scripts/ci/check-gate-needs.sh — the `*-gate` needs
# reconciliation — over throwaway workflow directories: a job missing from a
# gate's `needs:` fails and its control passes, the shapes that check nothing
# refuse with exit 2, and a scalar `needs:` reads like a sequence.
# The vanish tolerance is driven by stubbing the reader binary, not by a real
# race: one stub leaves the path gone (skipped), the other leaves it present
# and unreadable (still a refusal).
# Runs under `make check` (via `make scripts-test`) and the CI shellcheck job.
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
# shellcheck source=scripts/lib/common.sh
source "$REPO_ROOT/scripts/lib/common.sh"
GATE="$REPO_ROOT/scripts/ci/check-gate-needs.sh"

fails=0
WORK="$(mktemp -d)"
# shellcheck disable=SC2329 # invoked by `trap cleanup EXIT`; shellcheck 0.11
# misses that whenever the script ends in an explicit `exit`.
cleanup() { rm -rf "$WORK"; }
trap cleanup EXIT

# write_wf NAME — a workflow directory holding one file, read from stdin.
write_wf() {
	local dir="$WORK/$1"
	rm -rf "$dir"
	mkdir -p "$dir"
	cat >"$dir/wf.yml"
	printf '%s\n' "$dir"
}

# expect NAME WANT DIR — run the gate over DIR and compare its exit status.
expect() {
	local name="$1" want="$2" dir="$3" got=0
	"$GATE" --dir "$dir" >"$WORK/out" 2>&1 || got=$?
	die_if_killed "$name" "$got" "$want"
	if [[ "$got" == "$want" ]]; then
		printf 'ok   %s\n' "$name"
		return
	fi
	printf 'FAIL %s: want exit %s, got %s\n' "$name" "$want" "$got"
	awk '{ print "    " $0 }' "$WORK/out"
	fails=$((fails + 1))
}

expect_out() {
	local name="$1" pattern="$2"
	if grep -q -- "$pattern" "$WORK/out"; then
		printf 'ok   %s\n' "$name"
		return
	fi
	printf 'FAIL %s: no match for %s in:\n' "$name" "$pattern"
	awk '{ print "    " $0 }' "$WORK/out"
	fails=$((fails + 1))
}

# --- the red case, and the control that gives it meaning --------------------

dir="$(write_wf missing <<'YML'
name: t
on: [pull_request]
jobs:
  alpha:
    runs-on: ubuntu-latest
    steps: [{run: 'true'}]
  beta:
    runs-on: ubuntu-latest
    steps: [{run: 'true'}]
  t-gate:
    needs: [alpha]
    runs-on: ubuntu-latest
    steps: [{run: 'true'}]
YML
)"
expect "a job missing from the gate's needs fails" 1 "$dir"
expect_out "the finding names the job and the gate" 'beta'

dir="$(write_wf complete <<'YML'
name: t
on: [pull_request]
jobs:
  alpha:
    runs-on: ubuntu-latest
    steps: [{run: 'true'}]
  beta:
    runs-on: ubuntu-latest
    steps: [{run: 'true'}]
  t-gate:
    needs: [alpha, beta]
    runs-on: ubuntu-latest
    steps: [{run: 'true'}]
YML
)"
expect "the same workflow with every job listed passes" 0 "$dir"

# --- both spellings of `needs:` ---------------------------------------------

# A lone scalar is valid YAML for a single dependency, and reading only the
# sequence form would pass this by finding no needs to check against nothing.
dir="$(write_wf scalar <<'YML'
name: t
on: [pull_request]
jobs:
  alpha:
    runs-on: ubuntu-latest
    steps: [{run: 'true'}]
  t-gate:
    needs: alpha
    runs-on: ubuntu-latest
    steps: [{run: 'true'}]
YML
)"
expect "a scalar needs is read like a sequence" 0 "$dir"

# --- a gate is not required to wait on another gate -------------------------

dir="$(write_wf twogates <<'YML'
name: t
on: [pull_request]
jobs:
  alpha:
    runs-on: ubuntu-latest
    steps: [{run: 'true'}]
  first-gate:
    needs: [alpha]
    runs-on: ubuntu-latest
    steps: [{run: 'true'}]
  second-gate:
    needs: [alpha]
    runs-on: ubuntu-latest
    steps: [{run: 'true'}]
YML
)"
expect "a gate need not wait on another gate" 0 "$dir"

# --- refusals: a gate that checked nothing would otherwise read as clean -----

dir="$WORK/empty"
rm -rf "$dir"
mkdir -p "$dir"
expect "a directory with no workflows is a refusal" 2 "$dir"

dir="$(write_wf nogate <<'YML'
name: t
on: [pull_request]
jobs:
  alpha:
    runs-on: ubuntu-latest
    steps: [{run: 'true'}]
YML
)"
expect "a tree with no gate job at all is a refusal" 2 "$dir"

expect "a directory that does not exist is a refusal" 2 "$WORK/nope"

# --- a file that vanishes between the listing and the open ------------------

# stub_pathfilters BEHAVIOUR — write a stand-in for the reader binary and echo
# its path. It answers `jobs <file>` for every workflow except vanish.yml; for
# that one it fails the way the real binary does on an unopenable path, having
# first deleted the file (BEHAVIOUR=vanish) or left it alone (BEHAVIOUR=keep).
stub_pathfilters() {
	local path="$WORK/pathfilters-$1"
	cat >"$path" <<STUB
#!/usr/bin/env bash
set -euo pipefail
file="\$2"
if [[ "\${file##*/}" == vanish.yml ]]; then
	[[ "$1" == vanish ]] && rm -f "\$file"
	printf 'pathfilters: open %s: no such file or directory\n' "\$file" >&2
	exit 1
fi
printf 'alpha\t\nt-gate\talpha\n'
STUB
	chmod +x "$path"
	printf '%s\n' "$path"
}

dir="$(write_wf vanishing <<'YML'
name: t
on: [pull_request]
jobs:
  alpha:
    runs-on: ubuntu-latest
    steps: [{run: 'true'}]
  t-gate:
    needs: [alpha]
    runs-on: ubuntu-latest
    steps: [{run: 'true'}]
YML
)"
cp "$dir/wf.yml" "$dir/vanish.yml"

PATHFILTERS_BIN="$(stub_pathfilters vanish)" \
	expect "a workflow that vanished before the open is skipped" 0 "$dir"
expect_out "  and the skip is reported, not silent" 'disappeared between the listing and the open'

cp "$dir/wf.yml" "$dir/vanish.yml"
PATHFILTERS_BIN="$(stub_pathfilters keep)" \
	expect "a file still present and still unreadable is a refusal" 2 "$dir"

if ((fails > 0)); then
	printf '\n%d test(s) failed\n' "$fails" >&2
	exit 1
fi
printf '\nall tests passed\n'
