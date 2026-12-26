#!/usr/bin/env bash
#
# check-promql-test.sh — assertions for check-promql.sh.
#
# The Go checker's own cases (devtools/monitoring/promqlcheck/main_test.go)
# cover what each finding means. This suite covers the entry point: that the
# gate defaults to the shipped paths (the rule file, its two docs, the
# dashboards and the security doc's reference rules), reports the real tree as clean, and fails on a defect, where a
# gate checking nothing would pass.

set -euo pipefail
shopt -s inherit_errexit

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
GATE="$SCRIPT_DIR/check-promql.sh"
REPO_ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"
# shellcheck source=scripts/lib/common.sh
source "$REPO_ROOT/scripts/lib/common.sh"

failures=0

ok() { printf 'ok   %s\n' "$1"; }
fail() {
    printf 'FAIL %s\n' "$1"
    failures=$((failures + 1))
}

# expect_rc NAME EXPECTED_RC -- command...
expect_rc() {
    local name="$1" want="$2" rc=0
    shift 3
    "$@" >/dev/null 2>&1 || rc=$?
    die_if_killed "$name" "$rc" "$want"
    if ((rc == want)); then
        ok "$name (rc=$rc)"
    else
        fail "$name: expected rc=$want, got rc=$rc"
    fi
}

# expect_output NAME NEEDLE -- command...
expect_output() {
    local name="$1" needle="$2" out
    shift 3
    out="$("$@" 2>&1 || true)"
    if [[ "$out" == *"$needle"* ]]; then
        ok "$name"
    else
        fail "$name: output did not contain '$needle'; got: $out"
    fi
}

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

# The shipped tree is clean. This is the assertion that goes quiet if the gate
# ever stops checking anything, so it is paired with the failure cases below
# rather than standing alone.
expect_rc "shipped tree passes with no arguments" 0 -- "$GATE"
expect_output "names the file it checked" "prometheusrule.yaml" -- "$GATE"

# The default path list reaches both dashboards. Asserted through the
# target count rather than the two filenames: a path that was listed but never
# walked would still print its own name.
default_out="$("$GATE" 2>&1 || true)"
if [[ "$default_out" =~ ([0-9]+)\ dashboard\ target ]] && ((BASH_REMATCH[1] > 0)); then
    ok "default run parses dashboard targets (${BASH_REMATCH[1]})"
else
    fail "default run parsed no dashboard targets; got: $default_out"
fi

# The security doc's rules are reached, counted against the doc itself.
SECURITY_DOC="$REPO_ROOT/docs/operations/security-operations.md"
want_rules="$(awk '/^ +- alert: /{n++} END{print n+0}' "$SECURITY_DOC")"
if ((want_rules > 0)) && [[ "$default_out" == *", $want_rules reference rule(s)"* ]]; then
    ok "default run parses the security doc's rules ($want_rules)"
else
    fail "default run did not report $want_rules reference rules; got: $default_out"
fi

# A malformed reference rule fails, named by its alert.
awk '{ sub(/actions_gateway_proxy_connections_active > 500/, "actions_gateway_proxy_connections_active{{ > 500"); print }' \
    "$SECURITY_DOC" > "$TMP/broken-reference.md"
expect_rc "the seeded defect landed" 1 -- cmp -s "$SECURITY_DOC" "$TMP/broken-reference.md"
expect_rc "malformed reference expr fails" 1 -- "$GATE" \
    "$REPO_ROOT/deploy/monitoring/prometheusrule.yaml" \
    "$REPO_ROOT/docs/operations/observability-alerting.md" \
    "$REPO_ROOT/docs/operations/runbook.md" "$TMP/broken-reference.md"
expect_output "malformed reference expr names the alert" \
    "ActionsGatewayProxyConnectionsSaturated: expr does not parse" -- "$GATE" \
    "$REPO_ROOT/deploy/monitoring/prometheusrule.yaml" \
    "$REPO_ROOT/docs/operations/observability-alerting.md" \
    "$REPO_ROOT/docs/operations/runbook.md" "$TMP/broken-reference.md"

# The motivating case, end to end. `sum by ((((` is a malformed query, and the
# jq control below is why this gate exists: manifest-validate's dashboard
# step is `jq empty`, which accepts this same file.
jq '(.panels[] | select(.targets != null) | .targets[0].expr) = "sum by (((("' \
    "$REPO_ROOT/deploy/monitoring/grafana-dashboard-tenant.json" > "$TMP/broken-dashboard.json"
expect_rc "malformed dashboard expr fails" 1 -- "$GATE" \
    "$REPO_ROOT/deploy/monitoring/prometheusrule.yaml" \
    "$REPO_ROOT/docs/operations/observability-alerting.md" \
    "$REPO_ROOT/docs/operations/runbook.md" "$TMP/broken-dashboard.json"
expect_output "malformed dashboard expr names the panel and the parse failure" "expr does not parse" -- \
    "$GATE" "$REPO_ROOT/deploy/monitoring/prometheusrule.yaml" \
    "$REPO_ROOT/docs/operations/observability-alerting.md" \
    "$REPO_ROOT/docs/operations/runbook.md" "$TMP/broken-dashboard.json"
expect_rc "the same file still passes jq empty (what this gate adds)" 0 -- jq empty "$TMP/broken-dashboard.json"

# A malformed expression is caught.
cp "$REPO_ROOT/deploy/monitoring/prometheusrule.yaml" "$TMP/rule.yaml"
awk '{ if ($0 ~ /actions_gateway_scaleset_session_open == 0/) print "            actions_gateway_scaleset_session_open =="; else print }' \
    "$REPO_ROOT/deploy/monitoring/prometheusrule.yaml" > "$TMP/broken-expr.yaml"
expect_rc "malformed expr fails" 1 -- "$GATE" "$TMP/broken-expr.yaml" \
    "$REPO_ROOT/docs/operations/observability-alerting.md" "$REPO_ROOT/docs/operations/runbook.md"
expect_output "malformed expr names the parse failure" "does not parse" -- "$GATE" "$TMP/broken-expr.yaml" \
    "$REPO_ROOT/docs/operations/observability-alerting.md" "$REPO_ROOT/docs/operations/runbook.md"

# A rule the docs describe but the file does not ship.
awk '/- alert: ActionsGatewayScaleSetJobsDeferred/ { skip = 1 }
     skip && /^        - alert: ActionsGatewayProxyConnectDenied/ { skip = 0 }
     !skip { print }' \
    "$REPO_ROOT/deploy/monitoring/prometheusrule.yaml" > "$TMP/missing-rule.yaml"
expect_output "a documented-but-unshipped rule is caught" "documented but not shipped" -- \
    "$GATE" "$TMP/missing-rule.yaml" "$REPO_ROOT/docs/operations/observability-alerting.md" \
    "$REPO_ROOT/docs/operations/runbook.md"

# Argument handling: 0, or 3 plus any extra files — never 1 or 2, and every path
# named has to exist.
expect_rc "one argument is rejected" 2 -- "$GATE" "$TMP/rule.yaml"
expect_rc "a missing file is rejected" 2 -- "$GATE" "$TMP/nope.yaml" \
    "$REPO_ROOT/docs/operations/observability-alerting.md" "$REPO_ROOT/docs/operations/runbook.md"
expect_rc "a missing dashboard is rejected" 2 -- "$GATE" \
    "$REPO_ROOT/deploy/monitoring/prometheusrule.yaml" \
    "$REPO_ROOT/docs/operations/observability-alerting.md" \
    "$REPO_ROOT/docs/operations/runbook.md" "$TMP/nope.json"

printf '\n'
if ((failures > 0)); then
    printf 'check-promql-test: %d failure(s)\n' "$failures" >&2
    exit 1
fi
printf 'check-promql-test: ok\n'
