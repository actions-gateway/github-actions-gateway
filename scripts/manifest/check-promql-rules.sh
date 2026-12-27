#!/usr/bin/env bash
#
# check-promql-rules.sh — run promtool's rule unit tests against the shipped
# PrometheusRule and the dashboards' counting panels.
#
# promtool reads a bare rule file with top-level `groups:`, so this extracts the
# CR's spec into one beside copies of the test files, which name it rules.yaml.
# Each dashboard panel that uses increase() becomes a recording rule named
# panel:<dashboard>:<panel id>:<refId> in panels.yaml.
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
# JSON is YAML, so promtool reads jq's output as a rule file. A six-hour range
# and a rate of 1 stand in for the reader's own choices.
jq -n '
    def panels: .panels[]? | ., panels;
    [inputs
        | (input_filename | capture("grafana-dashboard-(?<name>[a-z]+)\\.json$").name) as $dashboard
        | panels | .id as $id
        | .targets[]? | select(.expr // "" | contains("increase("))
        | {
            record: "panel:\($dashboard):\($id):\(.refId)",
            expr: (.expr
                | gsub("\\$(namespace|runner_group|runner_set)\\b"; ".*")
                | gsub("\\$__range\\b"; "6h")
                | gsub("\\$rate\\b"; "1"))
        }]
    | if length == 0 then error("no panel uses increase()") else . end
    | {groups: [{name: "panels", rules: .}]}
' deploy/monitoring/grafana-dashboard-*.json >"$WORKDIR/panels.yaml"
cp "${TEST_FILES[@]}" "$WORKDIR/"

promtool --version | sed -n 1p
(cd "$WORKDIR" && promtool test rules "${TEST_FILES[@]##*/}")
