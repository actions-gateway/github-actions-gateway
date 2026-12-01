#!/usr/bin/env bash
#
# semver-floor.sh — report the minimum semver bump the merged work already
# requires, and check that the release surface it reads is still derivable.
#
# Commits are classified by the paths they touched, checked against the surface
# publish.yml packages, and not by counting `feat` subjects. The classifying is
# done by devtools/release/semverfloor; this script is the entry point, so the
# gate map stays in scripts/. What it derives and what it cannot see is in that
# program's package comment and docs/operations/release.md § When to cut.
#
# --notes is the same classification read for the release notes: the commits a
# release publishes, the residue that reaches no released artifact, and the
# commits of other types (a base-image bump) that ship with no semver weight.
#
# Usage:
#   scripts/release/semver-floor.sh [FROM] [TO]
#   scripts/release/semver-floor.sh [FROM] [TO] --notes
#   scripts/release/semver-floor.sh --check-sources
#
# FROM defaults to the highest stable (non-RC) `v*` tag; TO defaults to
# `origin/main`, falling back to HEAD.
#
# Both reporting modes never fail: the floor is an input to the release decision
# in docs/operations/release.md § When to cut, and the notes enumeration is an
# input to § Writing the curated notes — neither is a verdict on one.
# --check-sources IS a gate — it exits non-zero when publish.yml has grown a
# release artifact the derivation does not cover, which is the one way this can
# go quietly wrong.

set -euo pipefail
shopt -s inherit_errexit

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=scripts/lib/common.sh
source "$SCRIPT_DIR/../lib/common.sh"
DEVTOOLS_DIR="$SCRIPT_DIR/../../devtools"

# Flags and positionals are collected apart so an option may sit on either side
# of FROM/TO. Folding them into one list loses whichever trails the positionals.
flags=()
positional=()
for arg in "$@"; do
    case "$arg" in
    -h | --help)
        awk 'NR>1 && /^#/ {sub(/^# ?/, ""); print; next} NR>1 {exit}' "$0"
        exit 0
        ;;
    --check-sources)
        flags+=("-check-sources")
        ;;
    --notes)
        flags+=("-notes")
        ;;
    -*)
        echo "semver-floor: unknown option: $arg" >&2
        exit 2
        ;;
    *)
        positional+=("$arg")
        ;;
    esac
done

if ((${#positional[@]} > 2)); then
    echo "semver-floor: expected at most FROM and TO, got ${#positional[@]}" >&2
    exit 2
fi

# Positional FROM/TO become the program's flags, so the program stays usable on
# its own without reproducing this script's argument shape.
args=()
if ((${#positional[@]} > 0)); then
    args+=("-from" "${positional[0]}")
fi
if ((${#positional[@]} > 1)); then
    args+=("-to" "${positional[1]}")
fi
if ((${#flags[@]} > 0)); then
    args+=("${flags[@]}")
fi

# Built and exec'd rather than `go run` for the same reason check-em-dash.sh is:
# the checker's exit status IS the gate's verdict, and `go run` prints its own
# "exit status 1" line on top of the findings. devtools/ is outside the Go
# workspace, hence GOWORK=off — see docs/development/go-workspaces.md.
bin="$(devtool_bin "$DEVTOOLS_DIR" release/semverfloor)"

exec "$bin" "${args[@]}"
