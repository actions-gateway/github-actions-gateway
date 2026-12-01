#!/usr/bin/env bash
#
# check-go-version.sh — enforce a single Go version across the workspace: the
# `go X.Y.Z` directive must be identical across go.work, every non-vendored
# go.mod, and every go.work.gen (consumed by `make manifests` via GOWORK=, so
# drift there breaks code generation). The canonical version is go.work's.
#
# It only compares declared versions and never bumps them. Bumping is a coupled
# change: docs/development/building.md § Go version bumps (the
# `GOTOOLCHAIN=local` coupling).
#
# Usage: scripts/go/check-go-version.sh

set -euo pipefail
shopt -s inherit_errexit

repo_root="$(git rev-parse --show-toplevel 2>/dev/null || pwd)"
cd "$repo_root"

# Collect the workspace's tracked module/workspace files, excluding the vendored
# trees (which carry upstream dependencies' own, unrelated `go` directives).
mapfile -t files < <(
    git ls-files -- 'go.work' '**/go.mod' 'go.mod' '**/go.work.gen' 'go.work.gen' \
        | grep -Ev '(^|/)vendor/' \
        | sort -u
)

if (( ${#files[@]} == 0 )); then
    printf 'check-go-version: no go.work/go.mod/go.work.gen files found\n' >&2
    exit 2
fi

# Extract the version token from the first `go X[.Y[.Z]]` directive in a file.
go_directive() {
    local file="$1"
    awk '/^go [0-9]/ { print $2; exit }' "$file"
}

canonical="$(go_directive go.work)"
if [[ -z "$canonical" ]]; then
    printf 'check-go-version: go.work has no go directive\n' >&2
    exit 2
fi

exit_code=0
offenders=()

fail() {
    local file="$1" msg="$2"
    if [[ -n "${GITHUB_ACTIONS:-}" ]]; then
        printf '::error file=%s::%s\n' "$file" "$msg"
    else
        printf 'check-go-version: %s: %s\n' "$file" "$msg" >&2
    fi
    exit_code=1
}

for file in "${files[@]}"; do
    version="$(go_directive "$file")"
    if [[ -z "$version" ]]; then
        fail "$file" "no \`go\` directive found"
        offenders+=("$file")
        continue
    fi
    if [[ "$version" != "$canonical" ]]; then
        fail "$file" "go directive is '$version'; expected '$canonical' (canonical, from go.work)"
        offenders+=("$file")
    fi
done

if (( exit_code != 0 )); then
    printf '\ncheck-go-version: Go version drift detected. All go.work, go.mod, and\n' >&2
    printf 'go.work.gen files must declare the same go directive as go.work (%s).\n' "$canonical" >&2
    printf 'Offending files: %s\n' "${offenders[*]}" >&2
    printf 'Align the drifted file(s) to %s — do not bump go.work up to match them\n' "$canonical" >&2
    printf '(a version bump is a coupled change; see CLAUDE.md / reference docs).\n' >&2
    exit 1
fi

printf 'check-go-version: all %d files declare go %s\n' "${#files[@]}" "$canonical"
