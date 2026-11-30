#!/usr/bin/env bash
#
# check-plan-index.sh — fail when docs/plan/README.md and the docs/plan/ tree
# disagree, or when a plan's Status cell or Status paragraph claims a state the
# backlog store or the published release tag contradicts. Seven invariants,
# numbered at their check sites below and argued in
# docs/development/maintaining-backlog.md § "What `make plan-index-check` holds".
#
# Usage: scripts/docs/check-plan-index.sh    (make plan-index-check)
set -euo pipefail
shopt -s inherit_errexit

# The library is resolved from this script's own location, not from the git root
# below: the root is whatever tree the gate is pointed at, which the test suite
# scopes to a throwaway repo that has no scripts/lib/.
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=scripts/lib/common.sh
source "$SCRIPT_DIR/../lib/common.sh"

repo_root="$(git rev-parse --show-toplevel 2>/dev/null || pwd)"
# scripts/docs/git-merge-plan-index-test.sh runs this gate inside a replica repo
# and reads the three assignments below to decide what that replica must hold,
# so keep them literal `name="$repo_root/<path>"` lines. Anything computed is
# invisible to that reader, and the replica then goes missing an input the gate
# requires -- which reads there as the merge driver having broken the index.
readme="$repo_root/docs/plan/README.md"
store="$repo_root/docs/queue"
plan_dir="$repo_root/docs/plan"

if [[ ! -f "$readme" ]]; then
    printf 'check-plan-index: required file not found: %s\n' "$readme" >&2
    exit 2
fi
if [[ ! -d "$store" ]]; then
    printf 'check-plan-index: required directory not found: %s\n' "$store" >&2
    exit 2
fi

# --- README extraction -------------------------------------------------------
# Each table row is `| [text](target) | ... |`; the column-1 link is the plan.
# Active rows (before "## Archive") link a bare "<name>.md" (no slash); Archive
# rows (after it) link "archive/<name>.md". Regexes are strings (not /.../) so
# the "/" in a character class cannot terminate them.

# Active plans whose Status cell claims open work — these must be backed by a
# live item (invariant 1). The marker is read from column 3 rather than from the
# whole line: a Scope cell describing what a plan is about can carry a ❌ in
# prose, and charging the row for it would gate the description instead of the
# claim. Emits `plan<TAB>linked-IDs` so the cell's own links count as backing.
mapfile -t open_rows < <(awk '
    /^## Archive/ { exit }
    /^\| \[/ && $0 !~ /ⓘ/ {
        line = $0
        gsub(/\\\|/, "\001", line)
        if (split(line, col, "|") != 5) next
        if (col[4] !~ /⚠️|❌|🚧|🔲/) next
        if (!match($0, "\\]\\([^/):]+\\.md\\)")) next
        plan = substr($0, RSTART + 2, RLENGTH - 3)
        ids = ""
        cell = col[4]
        while (match(cell, "\\.\\./queue/Q[0-9]+\\.md")) {
            id = substr(cell, RSTART + 9, RLENGTH - 12)
            ids = ids " " id
            cell = substr(cell, RSTART + RLENGTH)
        }
        print plan "\t" ids
    }
' "$readme" | sort -u)

# Active plans whose Status cell says the work is done — these must be archived
# unless a live item still references them (invariant 6). Same column-3 read and
# same ⓘ exemption as open_rows above, for the same reasons.
mapfile -t done_rows < <(awk '
    /^## Archive/ { exit }
    /^\| \[/ && $0 !~ /ⓘ/ {
        line = $0
        gsub(/\\\|/, "\001", line)
        if (split(line, col, "|") != 5) next
        if (col[4] !~ /✅/) next
        if (col[4] ~ /⚠️|❌|🚧|🔲/) next
        if (!match($0, "\\]\\([^/):]+\\.md\\)")) next
        plan = substr($0, RSTART + 2, RLENGTH - 3)
        ids = ""
        cell = col[4]
        while (match(cell, "\\.\\./queue/Q[0-9]+\\.md")) {
            id = substr(cell, RSTART + 9, RLENGTH - 12)
            ids = ids " " id
            cell = substr(cell, RSTART + RLENGTH)
        }
        print plan "\t" ids
    }
' "$readme" | sort -u)

# Active plans INCLUDING ⓘ rows — the full active index (invariant 2, active side).
mapfile -t indexed_active < <(awk '
    /^## Archive/ { exit }
    /^\| \[/ {
        if (match($0, "\\]\\([^/):]+\\.md\\)")) {
            print substr($0, RSTART + 2, RLENGTH - 3)
        }
    }
' "$readme" | sort -u)

# Archived plans — column-1 "archive/<name>.md" links after "## Archive"
# (invariant 2, archive side). Basename only, to compare against the disk tree.
mapfile -t indexed_archive < <(awk '
    seen && /^\| \[/ {
        if (match($0, "\\]\\(archive/[^):]+\\.md\\)")) {
            s = substr($0, RSTART + 2, RLENGTH - 3)
            sub(/^archive\//, "", s)
            print s
        }
    }
    /^## Archive/ { seen = 1 }
' "$readme" | sort -u)

# --- disk enumeration --------------------------------------------------------
mapfile -t disk_active < <(find "$plan_dir" -maxdepth 1 -name '*.md' ! -name 'README.md' -exec basename {} \; | sort -u)
mapfile -t disk_archive < <(find "$plan_dir/archive" -maxdepth 1 -name '*.md' -exec basename {} \; 2>/dev/null | sort -u)

# --- helpers -----------------------------------------------------------------
# contains <needle> <haystack...> — exact-match membership test.
contains() {
    local needle="$1"; shift
    local x
    for x in "$@"; do
        [[ "$x" == "$needle" ]] && return 0
    done
    return 1
}

errors=0

# The current release, and where it was read from — resolve_release_tag in
# scripts/lib/common.sh, shared with check-release-pins.sh and check-roadmap.sh
# so every gate means the same thing by "the release an adopter is running".
IFS=$'\t' read -r release_tag tag_source < <(resolve_release_tag "$repo_root") || true
release_minor=""
if [[ -n "${release_tag:-}" ]]; then
    release_minor="${release_tag#v}"
    release_minor="${release_minor%.*}"
fi

# shipped <X.Y> — true when the project has released at or past that line.
shipped() {
    [[ -n "$release_minor" ]] &&
        [[ "$(printf '%s\n%s\n' "$1" "$release_minor" | sort -V | head -1)" == "$1" ]]
}

# unreleased_release_plan <plan> — true for a release-X.Y.md whose release has
# not been tagged, which invariants 1 and 6 leave active. A tagless tree counts
# every release as unreleased.
unreleased_release_plan() {
    [[ "$1" =~ ^release-([0-9]+\.[0-9]+)\.md$ ]] || return 1
    ! shipped "${BASH_REMATCH[1]}"
}

# Invariant 1: a row claiming open work must be backed by a live item.
unbacked=()
for row in ${open_rows+"${open_rows[@]}"}; do
    IFS=$'\t' read -r plan ids <<<"$row"
    unreleased_release_plan "$plan" && continue
    backed=""
    # An item targeting the plan. Restricted to item files: the store's README
    # is a page about the backlog, and a plan named in its prose would back a
    # row that no item carries.
    if grep -rqF --include='Q*.md' "$plan" "$store"; then
        backed=1
    fi
    # Or an ID the cell links, which must still exist as an item. Invariant 3
    # already rejects a link to a dead one, so a stale link cannot back a row.
    for id in $ids; do
        [[ -f "$store/$id.md" ]] && backed=1
    done
    [[ -n "$backed" ]] || unbacked+=("$plan")
done
if (( ${#unbacked[@]} > 0 )); then
    errors=1
    {
        printf 'check-plan-index: %d active plan(s) in docs/plan/README.md claim open work no backlog item carries.\n' "${#unbacked[@]}"
        printf 'Either the work is done — flip the Status cell to ✅ and archive the plan (git mv to\n'
        printf 'docs/plan/archive/, move its README row to the Archive table, rebase its links) — or it is\n'
        printf 'real and unfiled, so file the item. If the plan is ongoing spec/strategy/research with no\n'
        printf 'progress to track, mark its README row ⓘ. See\n'
        printf 'docs/development/maintaining-backlog.md#archiving-completed-plan-docs\n'
        for c in "${unbacked[@]}"; do printf '  - docs/plan/%s\n' "$c"; done
    } >&2
fi

# Invariant 6: a row saying the work is done, referenced by no live item, is
# archive-ready and must be archived. The backing test is invariant 1's, read the
# other way round: there, backing is what makes an open claim legal; here, the
# ABSENCE of backing is what makes a done plan due for the archive.
unarchived=()
for row in ${done_rows+"${done_rows[@]}"}; do
    IFS=$'\t' read -r plan ids <<<"$row"
    unreleased_release_plan "$plan" && continue
    referenced=""
    if grep -rqF --include='Q*.md' "$plan" "$store"; then
        referenced=1
    fi
    for id in $ids; do
        [[ -f "$store/$id.md" ]] && referenced=1
    done
    [[ -n "$referenced" ]] || unarchived+=("$plan")
done
if (( ${#unarchived[@]} > 0 )); then
    errors=1
    {
        printf 'check-plan-index: %d active plan(s) in docs/plan/README.md are done and referenced by no live item.\n' "${#unarchived[@]}"
        printf 'Archive each one in this change rather than leaving it for an audit: git mv to\n'
        printf 'docs/plan/archive/, move its README row to the Archive table, rebase the links in the\n'
        printf 'moved doc and the links pointing at it, and re-path any em-dash ceiling it carries.\n'
        printf 'If the plan is retained deliberately — a validation record, or standing rationale with\n'
        printf 'no progress to track — mark its README row ⓘ. See\n'
        printf 'docs/development/maintaining-backlog.md#archiving-completed-plan-docs\n'
        for c in "${unarchived[@]}"; do printf '  - docs/plan/%s\n' "$c"; done
    } >&2
fi

# Invariant 2a (disk → README): every plan file has a row in the matching section.
missing_active=()
for f in "${disk_active[@]}"; do
    contains "$f" "${indexed_active[@]}" || missing_active+=("$f")
done
missing_archive=()
for f in "${disk_archive[@]}"; do
    contains "$f" "${indexed_archive[@]}" || missing_archive+=("$f")
done
if (( ${#missing_active[@]} + ${#missing_archive[@]} > 0 )); then
    errors=1
    {
        printf 'check-plan-index: %d plan file(s) on disk have no row in docs/plan/README.md.\n' "$(( ${#missing_active[@]} + ${#missing_archive[@]} ))"
        printf 'Add a row so the plan is visible in the index — see the Conventions at the end of docs/plan/README.md.\n'
        for c in "${missing_active[@]}"; do printf '  - docs/plan/%s (needs an active-section row)\n' "$c"; done
        for c in "${missing_archive[@]}"; do printf '  - docs/plan/archive/%s (needs an Archive-section row)\n' "$c"; done
    } >&2
fi

# Invariant 2b (README → disk): every row points at a file that exists.
dangling_active=()
for f in "${indexed_active[@]}"; do
    contains "$f" "${disk_active[@]}" || dangling_active+=("$f")
done
dangling_archive=()
for f in "${indexed_archive[@]}"; do
    contains "$f" "${disk_archive[@]}" || dangling_archive+=("$f")
done
if (( ${#dangling_active[@]} + ${#dangling_archive[@]} > 0 )); then
    errors=1
    {
        printf 'check-plan-index: %d docs/plan/README.md row(s) link a file that does not exist.\n' "$(( ${#dangling_active[@]} + ${#dangling_archive[@]} ))"
        printf 'Fix the link target, or remove the row if the plan is gone.\n'
        for c in "${dangling_active[@]}"; do printf '  - row links %s — no such file in docs/plan/\n' "$c"; done
        for c in "${dangling_archive[@]}"; do printf '  - row links archive/%s — no such file in docs/plan/archive/\n' "$c"; done
    } >&2
fi

# Invariant 3: a Status cell links a QNNN iff that item is still in the store.
# One awk pass over both files — the live-ID list first, then the active part of
# README. Escaped pipes are protected before the column split: a `\|` inside a
# cell shifts every column after it.
#
# The live set is the store's filenames. It is written to a file rather
# than passed with -v because awk's two-file FNR == NR idiom is what the second
# pass already uses, and an ID list is exactly one ID per line.
ids_file="$(mktemp)"
trap 'rm -f "$ids_file"' EXIT
find "$store" -maxdepth 1 -name 'Q*.md' -exec basename {} .md \; | sort > "$ids_file"
mapfile -t cell_findings < <(awk '
    FNR == NR { anchor[$0] = 1; next }
    /^## Archive/ { archived = 1 }
    archived { next }
    /^\| \[/ {
        line = $0
        gsub(/\\\|/, "\001", line)
        if (split(line, col, "|") != 5) {
            print "shape\t" FNR "\t"
            next
        }
        cell = col[4]
        # Linked IDs first, removing each match so the bare scan cannot see it.
        while (match(cell, "\\[Q[0-9]+\\]\\(\\.\\./queue/Q[0-9]+\\.md\\)")) {
            split(substr(cell, RSTART, RLENGTH), part, "]")
            label = substr(part[1], 2)
            target = substr(part[2], index(part[2], "/") + 1)
            sub(/^queue\//, "", target)
            sub(/\.md\)$/, "", target)
            if (label != target) {
                print "mismatch\t" FNR "\t" label " -> " target
            } else if (!(label in anchor)) {
                print "dangling\t" FNR "\t" label
            }
            cell = substr(cell, 1, RSTART - 1) substr(cell, RSTART + RLENGTH)
        }
        while (match(cell, "Q[0-9]+")) {
            id = substr(cell, RSTART, RLENGTH)
            if (id in anchor) {
                print "unlinked\t" FNR "\t" id
            }
            cell = substr(cell, RSTART + RLENGTH)
        }
    }
' "$ids_file" "$readme")

shape=() dangling=() unlinked=() mismatch=()
for f in "${cell_findings[@]}"; do
    IFS=$'\t' read -r kind lineno id <<<"$f"
    case "$kind" in
    shape) shape+=("$lineno") ;;
    dangling) dangling+=("$lineno"$'\t'"$id") ;;
    unlinked) unlinked+=("$lineno"$'\t'"$id") ;;
    mismatch) mismatch+=("$lineno"$'\t'"$id") ;;
    esac
done

if (( ${#shape[@]} > 0 )); then
    errors=1
    {
        printf 'check-plan-index: %d docs/plan/README.md plan row(s) do not have exactly three columns.\n' "${#shape[@]}"
        printf 'Every plan row carries three: plan, scope, status. A row missing its Status cell shows no\n'
        printf 'status at all, and leaves nothing for the Queue-row check below to read.\n'
        for c in "${shape[@]}"; do printf '  - docs/plan/README.md:%s\n' "$c"; done
    } >&2
fi

if (( ${#dangling[@]} > 0 )); then
    errors=1
    {
        printf 'check-plan-index: %d Status cell(s) link a Queue row that no longer exists.\n' "${#dangling[@]}"
        printf 'The row closed, so the cell summarizes work that has finished and is stale by construction.\n'
        printf 'Re-read it against the plan doc, then write the ID bare — the closed form — or drop it. See\n'
        printf 'docs/development/maintaining-backlog.md#closing-a-row-what-else-moves\n'
        for c in "${dangling[@]}"; do
            IFS=$'\t' read -r l i <<<"$c"
            printf '  - docs/plan/README.md:%s links %s, which is no longer an item in docs/queue/\n' "$l" "$i"
        done
    } >&2
fi

if (( ${#unlinked[@]} > 0 )); then
    errors=1
    {
        printf 'check-plan-index: %d Status cell(s) name a live Queue row without linking it.\n' "${#unlinked[@]}"
        printf 'A bare ID is the closed form and nothing notices when it goes stale. Write [QNNN](../queue/QNNN.md)\n'
        printf 'so closing the row breaks the anchor and forces the cell to be re-read.\n'
        for c in "${unlinked[@]}"; do
            IFS=$'\t' read -r l i <<<"$c"
            printf '  - docs/plan/README.md:%s names %s, which is still an item in docs/queue/\n' "$l" "$i"
        done
    } >&2
fi

if (( ${#mismatch[@]} > 0 )); then
    errors=1
    {
        printf 'check-plan-index: %d Status cell link(s) label one Queue row and point at another.\n' "${#mismatch[@]}"
        printf 'doc-links validates the target only, so a mismatched label reads as correct forever.\n'
        for c in "${mismatch[@]}"; do
            IFS=$'\t' read -r l i <<<"$c"
            printf '  - docs/plan/README.md:%s links %s\n' "$l" "$i"
        done
    } >&2
fi

# Invariant 4: a shipped release's row cannot still read as open.
# One record per active `release-X.Y.md` row: line, plan file, and the cell's
# leading status marker (the convention every row in this file follows).
mapfile -t release_rows < <(awk '
    /^## Archive/ { archived = 1 }
    archived { next }
    /^\| \[/ {
        line = $0
        gsub(/\\\|/, "\001", line)
        if (split(line, col, "|") != 5) next
        if (!match(col[2], "\\]\\(release-[0-9]+\\.[0-9]+\\.md\\)")) next
        plan = substr(col[2], RSTART + 2, RLENGTH - 3)
        cell = col[4]
        sub(/^[ \t]+/, "", cell)
        marker = cell
        sub(/[ \t].*$/, "", marker)
        print FNR "\t" plan "\t" marker
    }
' "$readme")

release_checked=0
if (( ${#release_rows[@]} > 0 )) && [[ -z "${release_tag:-}" ]]; then
    printf 'check-plan-index: release-row check SKIPPED — no stable vX.Y.Z tag locally or on\n'
    printf '                  origin, so no published release can contradict a cell (fresh fork).\n'
    printf '                  The shared-line check is skipped with it.\n'
elif (( ${#release_rows[@]} > 0 )); then
    stale_release=()
    for rec in "${release_rows[@]}"; do
        IFS=$'\t' read -r lineno plan marker <<<"$rec"
        minor="${plan#release-}"
        minor="${minor%.md}"
        shipped "$minor" || continue
        release_checked=$(( release_checked + 1 ))
        case "$marker" in
        ❌ | 🔲 | 🚧) stale_release+=("$lineno"$'\t'"$plan"$'\t'"$marker") ;;
        esac
    done
    if (( ${#stale_release[@]} > 0 )); then
        errors=1
        {
            printf 'check-plan-index: %d release row(s) read as open for a release that has shipped.\n' "${#stale_release[@]}"
            printf 'The tag is the fact and the cell is the claim, so the cell is what changes. Re-read it\n'
            printf 'against the plan doc and mark the release ✅ — or ⚠️ if a Queue row genuinely remains.\n'
            for c in "${stale_release[@]}"; do
                IFS=$'\t' read -r l p m <<<"$c"
                printf '  - docs/plan/README.md:%s %s is %s, but the project has released %s (from %s)\n' \
                    "$l" "$p" "$m" "$release_tag" "$tag_source"
            done
        } >&2
    fi
fi

# Invariant 7: an untagged release plan's shared lines name no item. A link into the
# store counts by its target, whatever its label says, since the target is what dies
# when the row closes. Every other link keeps its label and loses its target, so an
# anchor that spells an ID counts for nothing.
#
# untagged_release_plan <plan> — unreleased_release_plan, where a tag resolves.
untagged_release_plan() {
    [[ -n "${release_tag:-}" ]] && unreleased_release_plan "$1"
}
shared=()
while IFS=$'\t' read -r lineno plan ids; do
    untagged_release_plan "$plan" || continue
    for id in $ids; do shared+=("README.md:$lineno"$'\t'"$id"); done
done < <(awk '
    /^## Archive/ { exit }
    /^\| \[/ {
        line = $0
        gsub(/\\\|/, "\001", line)
        if (split(line, col, "|") != 5) next
        if (!match(col[2], "\\]\\(release-[0-9]+\\.[0-9]+\\.md\\)")) next
        plan = substr(col[2], RSTART + 2, RLENGTH - 3)
        ids = ""
        gsub(/\[[^]]*\]\(\.\.\/queue\//, "(", col[4])
        gsub(/\]\([^)]*\)/, "]", col[4])
        while (match(col[4], "Q[0-9]+")) {
            ids = ids " " substr(col[4], RSTART, RLENGTH)
            col[4] = substr(col[4], RSTART + RLENGTH)
        }
        print FNR "\t" plan "\t" ids
    }
' "$readme")
for f in ${disk_active+"${disk_active[@]}"}; do
    untagged_release_plan "$f" || continue
    while IFS=$'\t' read -r lineno id; do
        shared+=("$f:$lineno"$'\t'"$id")
    done < <(awk '
        /^## / { exit }
        {
            line = $0
            gsub(/\[[^]]*\]\(\.\.\/queue\//, "(", line)
            gsub(/\]\([^)]*\)/, "]", line)
            while (match(line, "Q[0-9]+")) {
                print FNR "\t" substr(line, RSTART, RLENGTH)
                line = substr(line, RSTART + RLENGTH)
            }
        }
    ' "$plan_dir/$f")
done
if (( ${#shared[@]} > 0 )); then
    errors=1
    {
        printf 'check-plan-index: %d item(s) named on the shared lines of an untagged release plan.\n' "${#shared[@]}"
        printf 'Every PR closing a gating item would rewrite the same line, so the batch merges one at a time.\n'
        printf 'Point the Status cell and the text above the first heading at the scope ledger, and say what\n'
        printf 'an item did in its own ledger row or under its own heading. See\n'
        printf 'docs/development/maintaining-backlog.md#cutting-a-release-the-scope-ledger\n'
        for c in "${shared[@]}"; do
            IFS=$'\t' read -r l i <<<"$c"
            printf '  - docs/plan/%s names %s\n' "$l" "$i"
        done
    } >&2
fi

# Invariant 5: a plan doc's own Status paragraph, bound the same way — the one
# above the file's first `##` heading, from that line to the blank line under it. The paragraphs around it carry the
# doc's scope, method and verdict, which describe the work rather than claim its
# state — the same cut invariant 3 makes when it reads column 3 and leaves the
# Scope cell alone, and the reason v2-api-gap-analysis.md is not charged for
# naming an item in its Goal sentence. Requiring the paragraph to sit above the
# first heading is what keeps a mid-doc one out: security.md carries a `**Status`
# line at 1035, a thousand lines below anything a reader takes as the rollup.
#
# extract_preamble FILE — print it as `line<TAB>text`, or nothing when the file
# has no `**Status` line above its first heading.
extract_preamble() {
    awk '
        /^## / { exit }
        /^\*\*Status/ { inpre = 1 }
        inpre && NF == 0 { exit }
        inpre { print FNR "\t" $0 }
    ' "$1"
}

pre_dangling=() pre_unlinked=() pre_mismatch=() pre_unpinned=()
preambles_checked=0
for f in ${disk_active+"${disk_active[@]}"}; do
    # Invariant 7 owns an untagged release plan's preamble.
    unreleased_release_plan "$f" && continue
    preamble="$(extract_preamble "$plan_dir/$f")"
    [[ -n "$preamble" ]] || continue
    # ⓘ exempts a preamble as it does an index row: an informational plan claims
    # no progress, so it carries nothing that can go stale.
    [[ "$preamble" == *ⓘ* ]] && continue
    preambles_checked=$(( preambles_checked + 1 ))

    # 5a, invariant 3's rule one file lower. The linked IDs are read and removed
    # first so the bare scan below cannot see the label inside a link.
    links_live=0
    while IFS=$'\t' read -r lineno kind id; do
        case "$kind" in
        live) links_live=1 ;;
        dangling) pre_dangling+=("$f:$lineno"$'\t'"$id") ;;
        unlinked) pre_unlinked+=("$f:$lineno"$'\t'"$id") ;;
        mismatch) pre_mismatch+=("$f:$lineno"$'\t'"$id") ;;
        esac
    done < <(awk '
        FNR == NR { anchor[$0] = 1; next }
        {
            lineno = $1
            sub(/^[0-9]+\t/, "")
            line = $0
            while (match(line, "\\[Q[0-9]+\\]\\(\\.\\./queue/Q[0-9]+\\.md\\)")) {
                split(substr(line, RSTART, RLENGTH), part, "]")
                label = substr(part[1], 2)
                target = substr(part[2], index(part[2], "/") + 1)
                sub(/^queue\//, "", target)
                sub(/\.md\)$/, "", target)
                if (label != target) {
                    print lineno "\tmismatch\t" label " -> " target
                } else if (!(label in anchor)) {
                    print lineno "\tdangling\t" label
                } else {
                    print lineno "\tlive\t" label
                }
                line = substr(line, 1, RSTART - 1) substr(line, RSTART + RLENGTH)
            }
            # Every other Markdown link goes next, label and all. An ID inside
            # one is already pinned to something a reader can follow, and
            # `[Option E / Q264](q264-scale-set-protocol.md)` is the shape that
            # would otherwise be charged for naming a row it does not link.
            while (match(line, "\\[[^]]*\\]\\([^)]*\\)")) {
                line = substr(line, 1, RSTART - 1) substr(line, RSTART + RLENGTH)
            }
            while (match(line, "Q[0-9]+")) {
                id = substr(line, RSTART, RLENGTH)
                if (id in anchor) { print lineno "\tunlinked\t" id }
                line = substr(line, RSTART + RLENGTH)
            }
        }
    ' "$ids_file" <(printf '%s\n' "$preamble"))

    # 5b, invariant 1's rule in its own direction. A plan the store still backs
    # has work in flight, so its preamble is a claim that will go stale — and an
    # unlinked claim has no anchor to lose when the row closes.
    if (( ! links_live )) && grep -rqF --include='Q*.md' "$f" "$store"; then
        first_line="${preamble%%$'\t'*}"
        pre_unpinned+=("$f:$first_line")
    fi
done

if (( ${#pre_unlinked[@]} > 0 )); then
    errors=1
    {
        printf 'check-plan-index: %d plan Status paragraph(s) name a live Queue row without linking it.\n' "${#pre_unlinked[@]}"
        printf 'A bare ID is the closed form and nothing notices when it goes stale. Write [QNNN](../queue/QNNN.md)\n'
        printf 'so closing the row breaks the anchor and forces the paragraph to be re-read.\n'
        for c in "${pre_unlinked[@]}"; do
            IFS=$'\t' read -r l i <<<"$c"
            printf '  - docs/plan/%s names %s, which is still an item in docs/queue/\n' "$l" "$i"
        done
    } >&2
fi

if (( ${#pre_dangling[@]} > 0 )); then
    errors=1
    {
        printf 'check-plan-index: %d plan Status paragraph(s) link a Queue row that no longer exists.\n' "${#pre_dangling[@]}"
        printf 'The row closed, so the paragraph summarizes work that has finished and is stale by construction.\n'
        printf 'Re-read it against the plan, then write the ID bare — the closed form — or drop it.\n'
        for c in "${pre_dangling[@]}"; do
            IFS=$'\t' read -r l i <<<"$c"
            printf '  - docs/plan/%s links %s, which is no longer an item in docs/queue/\n' "$l" "$i"
        done
    } >&2
fi

if (( ${#pre_mismatch[@]} > 0 )); then
    errors=1
    {
        printf 'check-plan-index: %d plan Status paragraph link(s) label one Queue row and point at another.\n' "${#pre_mismatch[@]}"
        printf 'doc-links validates the target only, so a mismatched label reads as correct forever.\n'
        for c in "${pre_mismatch[@]}"; do
            IFS=$'\t' read -r l i <<<"$c"
            printf '  - docs/plan/%s links %s\n' "$l" "$i"
        done
    } >&2
fi

if (( ${#pre_unpinned[@]} > 0 )); then
    errors=1
    {
        printf 'check-plan-index: %d plan Status paragraph(s) pin their claim to no live Queue row.\n' "${#pre_unpinned[@]}"
        printf 'The store still carries an item naming the plan, so the paragraph is a claim about work in\n'
        printf 'flight and nothing dies when that work lands. Link the live row(s) the paragraph is about, or\n'
        printf 'mark the plan ⓘ if it tracks no progress. merge-drivers-go.md read "Phase 1 in progress" for\n'
        printf 'four days after Phase 1 merged, and this is the half no gate could see (Q893).\n'
        for c in "${pre_unpinned[@]}"; do printf '  - docs/plan/%s\n' "$c"; done
    } >&2
fi

if (( errors )); then
    exit 1
fi

printf 'check-plan-index: ok (%d active, %d archived; every open-marked row backed by a live item, %d done row(s) still referenced rather than archive-ready, all indexed both ways, every Status-cell QNNN linked iff its row is live, %d shipped-release row(s) not reading as open, %d plan Status paragraph(s) read)\n' \
    "${#indexed_active[@]}" "${#indexed_archive[@]}" "${#done_rows[@]}" "$release_checked" "$preambles_checked"
