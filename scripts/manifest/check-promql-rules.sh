#!/usr/bin/env bash
#
# check-promql-rules.sh — run promtool's rule unit tests against the shipped
# PrometheusRule.
#
# promtool reads a bare rule file with top-level `groups:`, so this extracts the
# CR's spec into one beside copies of the test files, which name it rules.yaml.
# Why this is promtool rather than devtools/monitoring/promqlcheck:
# docs/development/testing.md § The PromQL gate.
#
# Usage:
#   check-promql-rules.sh [RULE_FILE TEST_FILE...]

set -euo pipefail
shopt -s inherit_errexit

RULE_FILE="${1:-deploy/monitoring/prometheusrule.yaml}"
TEST_FILES=("${@:2}")
if ((${#TEST_FILES[@]} == 0)); then
    TEST_FILES=(deploy/monitoring/tests/*-test.yaml)
fi

if ! command -v promtool >/dev/null 2>&1; then
    printf 'check-promql-rules: promtool is not on PATH; run scripts/ci/check-tools.sh promtool\n' >&2
    exit 2
fi

WORKDIR="$(mktemp -d)"
trap 'rm -rf "$WORKDIR"' EXIT

# The spec is the last top-level key and its body is indented two spaces.
awk '
    found { sub(/^  /, ""); print; next }
    /^spec:[[:space:]]*$/ { found = 1 }
    END { if (!found) exit 1 }
' "$RULE_FILE" >"$WORKDIR/rules.yaml" || {
    printf 'check-promql-rules: no top-level spec: in %s\n' "$RULE_FILE" >&2
    exit 2
}
cp "${TEST_FILES[@]}" "$WORKDIR/"

promtool --version | sed -n 1p
(cd "$WORKDIR" && promtool test rules "${TEST_FILES[@]##*/}")
