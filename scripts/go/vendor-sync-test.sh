#!/usr/bin/env bash
#
# Unit tests for how vendor-sync.sh, go-tidy-check.sh and vendor-check.sh judge
# the tree their flow leaves. Each case copies the scripts into a throwaway repo
# and runs them against a `go` stub, so nothing tidies or vendors this checkout.
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
cd "$REPO_ROOT"

fails=0
WORK="$REPO_ROOT/tmp/vendor-sync-test.$$"
trap 'rm -rf "$WORK"' EXIT INT TERM
mkdir -p "$WORK/bin"

# The stub replays how `go work sync` leaves a go.sum short: a sync that moves a
# requirement writes the new version's h1: line alone, and the next tidy adds the
# /go.mod line. SYNC picks how often the sync moves.
cat >"$WORK/bin/go" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
has() { grep -qxF -- "$1" go.sum 2>/dev/null; }
case "${1:-} ${2:-}" in
	"work edit") echo '{"Use":[{"DiskPath":"./api"}]}' ;;
	"mod tidy")
		echo tidy >>"$CALLS"
		# Only ./api holds module files the flow rewrites.
		[[ "${PWD##*/}" == api ]] || exit 0
		for v in v2 v3; do
			if has "x $v h1:a" && ! has "x $v/go.mod h1:b"; then
				echo "x $v/go.mod h1:b" >>go.sum
			fi
		done
		[[ -z "${TIDY_ADDS:-}" ]] || touch "$TIDY_ADDS"
		;;
	"work sync")
		cd api
		case "${SYNC:-none}" in
			once) has 'x v2 h1:a' || echo 'x v2 h1:a' >>go.sum ;;
			twice)
				if ! has 'x v2 h1:a'; then
					echo 'x v2 h1:a' >>go.sum
				elif ! has 'x v3 h1:a'; then
					echo 'x v3 h1:a' >>go.sum
				fi
				;;
			forever) echo "x again h1:$RANDOM$RANDOM" >>go.sum ;;
		esac
		;;
	"work vendor") [[ -z "${VENDOR_ADDS:-}" ]] || echo new >"$VENDOR_ADDS" ;;
	"mod vendor") ;;
	*) echo "go stub: unexpected: $*" >&2; exit 1 ;;
esac
STUB
chmod +x "$WORK/bin/go"

# new_repo — a committed repo holding the scripts under test, one workspace
# module and the three vendor trees.
new_repo() {
	rm -rf "$WORK/repo"
	mkdir -p "$WORK/repo/scripts/"{go,lib,release} "$WORK/repo/api" \
		"$WORK/repo/vendor" "$WORK/repo/tools/vendor" "$WORK/repo/devtools/vendor"
	cp scripts/go/{vendor-sync,go-work-tidy,go-tidy-check,vendor-check}.sh "$WORK/repo/scripts/go/"
	cp scripts/lib/common.sh "$WORK/repo/scripts/lib/"
	printf '#!/usr/bin/env bash\n' >"$WORK/repo/scripts/release/gen-third-party-notices.sh"
	chmod +x "$WORK/repo/scripts/release/gen-third-party-notices.sh"
	echo 'use ./api' >"$WORK/repo/go.work"
	echo 'module api' >"$WORK/repo/api/go.mod"
	echo 'x v1 h1:a' >"$WORK/repo/api/go.sum"
	echo 'module tools' >"$WORK/repo/tools/go.mod"
	echo 'module devtools' >"$WORK/repo/devtools/go.mod"
	echo old >"$WORK/repo/vendor/modules.txt"
	echo old >"$WORK/repo/tools/vendor/modules.txt"
	echo old >"$WORK/repo/devtools/vendor/modules.txt"
	git init -q "$WORK/repo"
	git -C "$WORK/repo" config maintenance.auto false
	git -C "$WORK/repo" add -A
	git -C "$WORK/repo" -c user.name=t -c user.email=t@example.com commit -q -m base
}

# run SCRIPT [VAR=VALUE...] — run SCRIPT in a fresh repo, setting rc, out and
# syncs (the tidy passes over ./api, one per `go work sync`).
run() {
	local script="$1"
	shift
	new_repo
	: >"$WORK/calls"
	rc=0
	out="$(cd "$WORK/repo" && env PATH="$WORK/bin:$PATH" CALLS="$WORK/calls" "$@" \
		"scripts/go/$script" 2>&1)" || rc=$?
	# Each go-work-tidy pass tidies api, devtools and tools.
	syncs=$(($(grep -c . "$WORK/calls" || true) / 3))
}

pass() { printf 'ok   %s\n' "$1"; }
fail() {
	printf 'FAIL %s: rc=%s passes=%s\n%s\n' "$1" "$rc" "$syncs" "$out" >&2
	fails=$((fails + 1))
}

# expect_converged NAME PASSES LINE — vendor-sync succeeded in PASSES passes and
# left LINE in go.sum.
expect_converged() {
	if ((rc == 0 && syncs == $2)) && grep -qxF -- "$3" "$WORK/repo/api/go.sum"; then
		pass "$1"
	else
		fail "$1"
	fi
}

run vendor-sync.sh SYNC=none
expect_converged 'vendor-sync: a tree in sync takes one pass' 1 'x v1 h1:a'
run vendor-sync.sh SYNC=once
expect_converged 'vendor-sync: a moved indirect gets its go.mod hash' 2 'x v2/go.mod h1:b'
run vendor-sync.sh SYNC=twice
expect_converged 'vendor-sync: a second move is followed too' 3 'x v3/go.mod h1:b'

run vendor-sync.sh SYNC=forever
if ((rc != 0 && syncs == 5)) && [[ "$out" == *'still changes module files after 5'* ]]; then
	pass 'vendor-sync: a sync that never settles fails at the bound'
else
	fail 'vendor-sync: a sync that never settles fails at the bound'
fi

# expect_gate NAME WANT TEXT — WANT is 0 or nonzero; the output holds TEXT.
expect_gate() {
	local got=0
	((rc == 0)) || got=nonzero
	if [[ "$got" == "$2" && "$out" == *"$3"* ]]; then
		pass "$1"
	else
		fail "$1"
	fi
}

run go-tidy-check.sh
expect_gate 'tidy-check: clean tree passes' 0 'are tidy'
run go-tidy-check.sh TIDY_ADDS=go.sum.new
expect_gate 'tidy-check: an unrelated untracked file passes' 0 'are tidy'
run go-tidy-check.sh TIDY_ADDS="$WORK/repo/devtools/go.sum"
expect_gate 'tidy-check: an untracked go.sum fails' nonzero 'untracked: devtools/go.sum'

run vendor-check.sh
expect_gate 'vendor-check: clean tree passes' 0 'are consistent'
for tree in vendor tools/vendor devtools/vendor; do
	run vendor-check.sh VENDOR_ADDS="$WORK/repo/$tree/new.go"
	expect_gate "vendor-check: an untracked file in $tree/ fails" nonzero "untracked: $tree/new.go"
done

if ((fails > 0)); then
	echo "vendor-sync-test: $fails failure(s)" >&2
	exit 1
fi
echo "vendor-sync-test: all assertions passed"
