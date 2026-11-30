#!/usr/bin/env bash
#
# alloc-queue-id.sh — allocate backlog Q-IDs by claiming `refs/queue-ids/QN` on
# the remote, one per title. Each title is searched for near-duplicates before
# its claim; candidates print to stderr and never block, so `ID=$(...)` works.
#
# Two traps for a rewrite: every claim points at the repository's root commit,
# never a branch tip, and the claim must fail on an existing ref, which
# `git push <sha>:<ref>` does not.
#
# Usage:
#   alloc-queue-id.sh "<title>"              # claim and print one ID
#   alloc-queue-id.sh "<title>" "<title>"    # one ID per title, one per line
#   alloc-queue-id.sh --target <link> "<title>"   # link the Item cell will carry
#
# Rationale and the alternatives considered: docs/development/queue-id-allocation.md

set -euo pipefail
shopt -s inherit_errexit

readonly REF_NS='refs/queue-ids'
# Bounds the advance-on-collision walk. Exceeding it means either a very large
# concurrent burst or a bug; either way, failing beats spinning.
readonly MAX_ATTEMPTS=25

die() {
	printf 'alloc-queue-id: %s\n' "$*" >&2
	exit 1
}

usage() {
	awk '/^# Usage:/,/^$/ { sub(/^#[[:space:]]?/, ""); print }' "$0"
}

# Repository slug (owner/name) for the API call.
repo_slug() {
	local slug
	slug=$(gh repo view --json nameWithOwner -q .nameWithOwner 2>/dev/null) ||
		die "could not resolve the GitHub repo. Is 'gh' authenticated? Try: gh auth status"
	printf '%s\n' "$slug"
}

# The object every claim points at. See property (1) in the header.
sentinel_sha() {
	local sha
	sha=$(git rev-list --max-parents=0 HEAD | tail -1)
	[[ -n "$sha" ]] || die 'could not resolve the root commit to anchor claims to'
	printf '%s\n' "$sha"
}

# Highest ID already claimed in the ref namespace. 0 when the namespace is empty.
highest_claimed() {
	git ls-remote origin "$REF_NS/*" 2>/dev/null |
		awk -F/ '$NF ~ /^Q[0-9]+$/ { n = substr($NF, 2) + 0; if (n > max) max = n } END { print max + 0 }'
}

# Highest ID appearing in the backlog file. This is a transition floor only:
# done rows are deleted, so the file's max can regress below an ID that was
# already used. The ref namespace is the durable high-water mark.
highest_in_store() {
	local store=$1 f base max=0 n
	[[ -d "$store" ]] || {
		printf '0\n'
		return
	}
	# The ID is the filename, not an anchor inside a shared table.
	# An empty store is a legitimate floor of 0, the same case a table with no
	# rows was, so nullglob rather than a failed glob reaching the loop.
	shopt -s nullglob
	for f in "$store"/Q*.md; do
		base=${f##*/}
		n=${base%.md}
		n=${n#Q}
		[[ "$n" =~ ^[0-9]+$ ]] || continue
		((n > max)) && max=$n
	done
	shopt -u nullglob
	printf '%s\n' "$max"
}

# Claim one ID. Returns 0 on success, 1 when the name is already taken, and
# dies on any other failure — a network or auth error must not be misread as a
# collision, or a transient outage would silently burn 25 IDs.
claim() {
	local id=$1 slug=$2 sha=$3 out rc=0
	out=$(gh api -X POST "repos/$slug/git/refs" \
		-f ref="$REF_NS/$id" -f sha="$sha" 2>&1) && return 0
	rc=$?
	[[ "$out" == *'Reference already exists'* ]] && return 1
	die "claiming $REF_NS/$id failed (exit $rc): $out"
}

# Advisory near-duplicate search for one title. Never fails the allocation: a
# broken matcher must not stop a row being filed.
search_duplicates() {
	local title=$1 target=$2 script
	script="$(dirname "$0")/find-duplicate-rows.sh"
	[[ -x "$script" ]] || return 0
	# No source argument: the matcher defaults to docs/queue/ and resolves it
	# from the repo root. Passing the old --file here would die into the
	# `|| true` below, which is the failure this call is least able to show —
	# the allocation still succeeds and the search just stops happening.
	"$script" ${target:+--target "$target"} "$title" >&2 || true
}

main() {
	local store target='' titles=()
	store="$(git rev-parse --show-toplevel)/docs/queue"

	while (($# > 0)); do
		case "$1" in
		--target)
			target=${2:-}
			shift 2
			;;
		-h | --help)
			usage
			exit 0
			;;
		-*) die "unknown argument: $1" ;;
		*)
			# An empty argument is how `make queue-id` spells "no TITLE given"
			# — the Makefile passes the variable through unconditionally so
			# the shell never re-parses a title's quotes or backticks.
			[[ -n "$1" ]] && titles+=("$1")
			shift
			;;
		esac
	done

	((${#titles[@]} > 0)) ||
		die 'wants the title of each row you are about to file — one argument per ID, so each gets a near-duplicate search'
	[[ -z "$target" ]] || ((${#titles[@]} <= 1)) || die '--target describes one row, so it takes at most one title'

	local title
	for title in ${titles[@]+"${titles[@]}"}; do
		search_duplicates "$title" "$target"
	done

	local count=${#titles[@]} floor claimed_max file_max
	claimed_max=$(highest_claimed)
	file_max=$(highest_in_store "$store")
	floor=$((claimed_max > file_max ? claimed_max : file_max))

	local slug sha candidate=$((floor + 1)) issued=0 attempts=0
	slug=$(repo_slug)
	sha=$(sentinel_sha)

	# The rank is the other half of filing a row and this script does not mint
	# it: a rank is a position between two neighbours, which only the filer
	# knows. What it can do is say where the mint lives, because nothing else on
	# this path did — 33 rows shared a rank at 25edfb0c4, all hand-written, and
	# `queue.py rank` warns about exactly that at mint time. Stderr, so
	# `ID=$(...)` still captures only the id.
	printf 'alloc-queue-id: rank the row with: make queue-rank ARGS="--after <rank> --before <rank>"  (also --head / --tail)\n' >&2
	printf '                It warns when the key it mints is one the store already holds, which a hand-written rank cannot.\n' >&2

	while ((issued < count)); do
		if claim "Q$candidate" "$slug" "$sha"; then
			printf 'Q%d\n' "$candidate"
			issued=$((issued + 1))
			attempts=0
		else
			attempts=$((attempts + 1))
			((attempts < MAX_ATTEMPTS)) ||
				die "gave up after $MAX_ATTEMPTS collisions at Q$candidate; inspect: git ls-remote origin '$REF_NS/*'"
		fi
		candidate=$((candidate + 1))
	done
}

main "$@"
