package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A minimal shipped/documented/runbook triple that all three checks pass. Each
// test mutates one of the three and asserts the finding, so every case starts
// from a green baseline — a check that stopped firing would otherwise be
// indistinguishable from a fixture that never tripped it.
const (
	goodRule = `apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
spec:
  groups:
    - name: actions-gateway
      rules:
        - alert: ActionsGatewayThing
          expr: |
            up == 0
          labels:
            severity: warning
          annotations:
            runbook_url: "https://example.test/operations/runbook/#actionsgatewaything"
            summary: "thing"
`
	goodDoc = "text\n\n```yaml\ngroups:\n  - name: actions-gateway\n    rules:\n\n" +
		"      - alert: ActionsGatewayThing\n" +
		"        expr: |\n          up == 0\n" +
		"        labels:\n          severity: warning\n" +
		"        annotations:\n" +
		"          runbook_url: \"https://example.test/operations/runbook/#actionsgatewaything\"\n" +
		"          summary: \"thing\"\n```\n"
	goodRunbook = "# Runbook\n\n## Alert Rule Reference\n\n### ActionsGatewayThing\n\n**Ticket.** Thing.\n"
)

func write(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return p
}

// runCase writes the three inputs and returns the findings.
func runCase(t *testing.T, ruleBody, docBody, runbookBody string) []string {
	t.Helper()
	dir := t.TempDir()
	rule := write(t, dir, "rule.yaml", ruleBody)
	doc := write(t, dir, "doc.md", docBody)
	runbook := write(t, dir, "runbook.md", runbookBody)
	findings, _, err := run(rule, doc, runbook, nil)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	return findings
}

func TestBaselineIsClean(t *testing.T) {
	if f := runCase(t, goodRule, goodDoc, goodRunbook); len(f) != 0 {
		t.Fatalf("baseline should be clean, got %v", f)
	}
}

func TestFindings(t *testing.T) {
	tests := []struct {
		name    string
		rule    string
		doc     string
		runbook string
		want    string
	}{
		{
			name: "expr does not parse",
			rule: strings.Replace(goodRule, "up == 0", "up ==", 1),
			doc:  strings.Replace(goodDoc, "up == 0", "up ==", 1),
			want: "expr does not parse",
		},
		{
			// A rule the docs describe that never shipped.
			name: "documented but not shipped",
			rule: strings.ReplaceAll(goodRule, "ActionsGatewayThing", "ActionsGatewayOther"),
			want: "is documented but not shipped",
		},
		{
			name: "shipped but not documented",
			doc:  strings.ReplaceAll(goodDoc, "ActionsGatewayThing", "ActionsGatewayOther"),
			want: "is shipped but not reproduced",
		},
		{
			// Same rule, drifted body.
			name: "summary drifted",
			doc:  strings.Replace(goodDoc, `summary: "thing"`, `summary: "other"`, 1),
			want: "has drifted from",
		},
		{
			name: "no runbook_url",
			rule: strings.Replace(goodRule, `            runbook_url: "https://example.test/operations/runbook/#actionsgatewaything"`+"\n", "", 1),
			doc:  strings.Replace(goodDoc, `          runbook_url: "https://example.test/operations/runbook/#actionsgatewaything"`+"\n", "", 1),
			want: "has no runbook_url annotation",
		},
		{
			name:    "runbook heading missing",
			runbook: "# Runbook\n\n## Alert Rule Reference\n",
			want:    "has no `### ActionsGatewayThing` entry",
		},
		{
			name:    "runbook documents an alert that does not ship",
			runbook: goodRunbook + "\n### ActionsGatewayGhost\n\n**Ticket.** Nothing ships this.\n",
			want:    "documents an alert that",
		},
		{
			name: "runbook_url anchor does not match the alert name",
			rule: strings.Replace(goodRule, "#actionsgatewaything", "#actionsgatewaysomethingelse", 1),
			doc:  strings.Replace(goodDoc, "#actionsgatewaything", "#actionsgatewaysomethingelse", 1),
			want: "does not end in #actionsgatewaything",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rule, doc, runbook := tc.rule, tc.doc, tc.runbook
			if rule == "" {
				rule = goodRule
			}
			if doc == "" {
				doc = goodDoc
			}
			if runbook == "" {
				runbook = goodRunbook
			}
			findings := runCase(t, rule, doc, runbook)
			for _, f := range findings {
				if strings.Contains(f, tc.want) {
					return
				}
			}
			t.Fatalf("no finding contained %q; got %v", tc.want, findings)
		})
	}
}

// A recording rule has no alert name and no runbook entry, so the runbook check
// must skip it rather than demand one.
func TestRecordingRuleNeedsNoRunbook(t *testing.T) {
	rule := `apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
spec:
  groups:
    - name: actions-gateway-slos
      rules:
        - record: actions_gateway:thing:rate5m
          expr: |
            rate(thing_total[5m])
`
	doc := "```yaml\ngroups:\n  - name: actions-gateway-slos\n    rules:\n\n" +
		"      - record: actions_gateway:thing:rate5m\n" +
		"        expr: |\n          rate(thing_total[5m])\n```\n"
	if f := runCase(t, rule, doc, "# Runbook\n"); len(f) != 0 {
		t.Fatalf("recording rule should need no runbook entry, got %v", f)
	}
}

// A fenced yaml block that is not a rule set (a config example) must not be
// read as one, or every doc gains a phantom empty group.
func TestNonRuleYAMLBlockIsSkipped(t *testing.T) {
	doc := goodDoc + "\n```yaml\nsomeConfig:\n  enabled: true\n```\n"
	if f := runCase(t, goodRule, doc, goodRunbook); len(f) != 0 {
		t.Fatalf("config example should be ignored, got %v", f)
	}
}

// A dashboard with one query at the top level and one under a collapsed row.
// Grafana nests a collapsed row's children and promotes them to siblings when
// expanded, so the fixture carries both shapes — the shipped dashboards have
// every row expanded, which would leave the recursion unexercised.
const goodDashboard = `{
  "title": "Fixture",
  "panels": [
    {"title": "Top", "targets": [{"refId": "A", "expr": "up == 0"}]},
    {"title": "Row", "type": "row", "collapsed": true, "panels": [
      {"title": "Nested", "targets": [{"refId": "B", "expr": "sum(rate(thing_total[5m]))"}]}
    ]}
  ]
}`

// runDashboard returns the findings and the number of targets the walk reached.
func runDashboard(t *testing.T, body string) ([]string, int) {
	t.Helper()
	dir := t.TempDir()
	path := write(t, dir, "dashboard.json", body)
	rule := write(t, dir, "rule.yaml", goodRule)
	doc := write(t, dir, "doc.md", goodDoc)
	runbook := write(t, dir, "runbook.md", goodRunbook)
	findings, n, err := run(rule, doc, runbook, []string{path})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	return findings, n.targets
}

func TestDashboardBaselineIsClean(t *testing.T) {
	findings, targets := runDashboard(t, goodDashboard)
	if len(findings) != 0 {
		t.Fatalf("baseline should be clean, got %v", findings)
	}
	// Both targets, not just the top-level one: a walk that stopped at the top
	// level would report clean here and miss every query under a collapsed row.
	if targets != 2 {
		t.Fatalf("walk reached %d targets, want 2 (one top-level, one under a collapsed row)", targets)
	}
}

func TestDashboardFindings(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{
			// `jq empty`, which is all manifest-validate applies to these
			// files, accepts this.
			name: "malformed expr in a top-level panel",
			body: strings.Replace(goodDashboard, "up == 0", "sum by ((((", 1),
			want: `panel "Top" target "A": expr does not parse`,
		},
		{
			// The same defect one level down. Without the recursion this case
			// passes and the gate silently covers only part of the dashboard.
			name: "malformed expr under a collapsed row",
			body: strings.Replace(goodDashboard, "sum(rate(thing_total[5m]))", "sum by ((((", 1),
			want: `panel "Row/Nested" target "B": expr does not parse`,
		},
		{
			name: "target with no expr",
			body: strings.Replace(goodDashboard, `"expr": "up == 0"`, `"expr": ""`, 1),
			want: `panel "Top" target "A" has no expr`,
		},
		{
			// The gate has to fail when it finds nothing to check. A dashboard
			// whose panels moved out of reach is the state a `jq empty` check passes.
			name: "no panels at all",
			body: `{"title": "Empty", "panels": []}`,
			want: "not exercising anything",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			findings, _ := runDashboard(t, tc.body)
			for _, f := range findings {
				if strings.Contains(f, tc.want) {
					return
				}
			}
			t.Fatalf("no finding contained %q; got %v", tc.want, findings)
		})
	}
}

// varDashboard exercises every position a variable reaches: a query variable
// inside a label matcher, a textbox in scalar position, and a built-in range
// variable in a range selector. Only the first parses verbatim.
const varDashboard = `{
  "title": "Vars",
  "templating": {"list": [
    {"name": "datasource", "type": "datasource"},
    {"name": "namespace", "type": "query", "query": {"query": "label_values(up, namespace)"}},
    {"name": "rate", "type": "textbox", "query": "0.096"}
  ]},
  "panels": [
    {"title": "Spend", "targets": [
      {"refId": "A", "expr": "sum(increase(thing_seconds_sum{namespace=~\"$namespace\"}[$__range])) / 3600 * $rate"}
    ]}
  ]
}`

func TestDashboardVariablesAreSubstituted(t *testing.T) {
	findings, targets := runDashboard(t, varDashboard)
	if len(findings) != 0 {
		t.Fatalf("variable-bearing dashboard should be clean, got %v", findings)
	}
	if targets != 1 {
		t.Fatalf("walk reached %d targets, want 1", targets)
	}
}

// The substitution must not become a way for a malformed expression to pass: the
// stand-in goes in, and what surrounds it still has to parse.
//
// The assertion is on the error's CONTENT, because an unsubstituted `$__range`
// also fails to parse. And the malformation is placed AFTER the variable: the
// parser reports its first error, so trailing parens put the variable first,
// and removing the substitution changes the reported error to `'$'`.
func TestSubstitutionStillParsesTheRest(t *testing.T) {
	body := strings.Replace(varDashboard, `/ 3600 * $rate`, `/ 3600 * $rate))))`, 1)
	// A needle that matches nothing leaves the fixture intact and the test
	// asserting whatever the untouched fixture happens to satisfy. varDashboard
	// is JSON in a raw string, so its quotes are backslash-escaped and a needle
	// carrying bare ones silently no-ops.
	if body == varDashboard {
		t.Fatal("the needle did not match, so this test is running the unmodified fixture")
	}
	findings, _ := runDashboard(t, body)
	for _, f := range findings {
		if !strings.Contains(f, "expr does not parse") {
			continue
		}
		if strings.Contains(f, "'$'") {
			t.Fatalf("the parse reached a variable, so substitution did not run: %s", f)
		}
		return
	}
	t.Fatalf("a malformed expression around a substituted variable should still fail; got %v", findings)
}

// Grafana supplies the `__`-prefixed variables and no dashboard declares them.
// Both positions are covered because they fail differently: inside a quoted
// matcher an unsubstituted name still parses and only the finding misfires,
// while in scalar position it reaches the parser and dies there.
//
// The body is built by concatenation rather than substituted into varDashboard.
// That fixture is JSON inside a Go raw string, so its quotes are already
// backslash-escaped and a needle written with bare quotes matches nothing.
func TestGrafanaBuiltinsAreNotReportedUndeclared(t *testing.T) {
	for _, expr := range []string{
		`rate(thing_total[$__interval]) * $__interval_ms / 1000`,
		`sum(increase(thing_total[$__range])) / $__range_s`,
		`sum(thing_total{from=\"$__from\",to=\"$__to\"})`,
		`sum(up{job=\"$__interval_ms\"})`,
		`sum(increase(thing_total[$__rate_interval]))`,
	} {
		t.Run(expr, func(t *testing.T) {
			body := `{"title":"T","templating":{"list":[]},` +
				`"panels":[{"title":"P","targets":[{"refId":"A","expr":"` + expr + `"}]}]}`
			findings, targets := runDashboard(t, body)
			if targets != 1 {
				t.Fatalf("the walk reached %d targets, want 1 - the fixture did not build", targets)
			}
			if len(findings) != 0 {
				t.Fatalf("a Grafana built-in should be clean, got %v", findings)
			}
		})
	}
}

// interval is the type a dashboard reaches for when it wants a variable window,
// and custom is its scalar sibling; both store a comma-separated option list that
// Grafana defaults to the first of. constant is spelled two ways, a bare string
// and an object carrying its own query key.
func TestLiteralVariableTypesAreSubstituted(t *testing.T) {
	for name, tc := range map[string]struct{ decl, expr string }{
		"interval":        {`{"name":"iv","type":"interval","query":"1m,5m,1h"}`, `rate(thing_total[$iv])`},
		"custom":          {`{"name":"cv","type":"custom","query":"0.096,0.048"}`, `sum(thing_total) * $cv`},
		"constant object": {`{"name":"kv","type":"constant","query":{"query":"0.5"}}`, `sum(thing_total) * $kv`},
	} {
		t.Run(name, func(t *testing.T) {
			body := `{"title":"T","templating":{"list":[` + tc.decl + `]},` +
				`"panels":[{"title":"P","targets":[{"refId":"A","expr":"` + tc.expr + `"}]}]}`
			findings, _ := runDashboard(t, body)
			if len(findings) != 0 {
				t.Fatalf("a declared literal variable should substitute, got %v", findings)
			}
		})
	}
}

// A variable the dashboard declares nowhere is the defect the substitution could
// otherwise hide. It is named rather than silently defaulted, because Grafana
// renders an error for it and a gate that accepted it would report the dashboard
// healthy.
func TestUndeclaredVariableIsReported(t *testing.T) {
	body := strings.Replace(varDashboard, "$rate", "$ratte", 1)
	findings, _ := runDashboard(t, body)
	for _, f := range findings {
		if strings.Contains(f, `uses $ratte, which the dashboard declares no template variable for`) {
			return
		}
	}
	t.Fatalf("an undeclared variable should be named; got %v", findings)
}

// A dashboard that declares no templating at all is the shape both shipped
// dashboards had before this pass existed, so it must stay clean.
func TestDashboardWithNoTemplatingIsClean(t *testing.T) {
	findings, _ := runDashboard(t, goodDashboard)
	if len(findings) != 0 {
		t.Fatalf("a dashboard with no templating should be clean, got %v", findings)
	}
}

// Malformed JSON is an error rather than a finding: the file could not be read
// at all, so reporting one unparseable query would understate it.
func TestDashboardMalformedJSONErrors(t *testing.T) {
	dir := t.TempDir()
	path := write(t, dir, "dashboard.json", `{"panels": [`)
	rule := write(t, dir, "rule.yaml", goodRule)
	doc := write(t, dir, "doc.md", goodDoc)
	runbook := write(t, dir, "runbook.md", goodRunbook)
	if _, _, err := run(rule, doc, runbook, []string{path}); err == nil {
		t.Fatal("malformed dashboard JSON should error, got nil")
	}
}

// With no dashboards the three original checks still run and the count is zero,
// so the shell entry point's three-argument form stays meaningful.
func TestNoDashboardsIsClean(t *testing.T) {
	dir := t.TempDir()
	rule := write(t, dir, "rule.yaml", goodRule)
	doc := write(t, dir, "doc.md", goodDoc)
	runbook := write(t, dir, "runbook.md", goodRunbook)
	findings, n, err := run(rule, doc, runbook, nil)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(findings) != 0 || n != (counts{}) {
		t.Fatalf("want clean and zero counts, got %v and %+v", findings, n)
	}
}

// goodReference has no runbook_url and no shipped twin, both of which the
// shipped-rule checks would report.
const goodReference = "```yaml\nnot: rules\n```\n\n```yaml\ngroups:\n  - name: reference\n    rules:\n" +
	"      - alert: ActionsGatewayReferenceOnly\n        expr: |\n          up == 0\n" +
	"      - alert: ActionsGatewayReferenceToo\n        expr: up == 1\n```\n"

func runReference(t *testing.T, body string) ([]string, counts, error) {
	t.Helper()
	dir := t.TempDir()
	return run(write(t, dir, "rule.yaml", goodRule), write(t, dir, "doc.md", goodDoc),
		write(t, dir, "runbook.md", goodRunbook), []string{write(t, dir, "reference.md", body)})
}

func TestReferenceDocGetsNoShippedRulePolicy(t *testing.T) {
	findings, n, err := runReference(t, goodReference)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(findings) != 0 || n.referenceRules != 2 {
		t.Fatalf("want clean and 2 rules, got %v and %d", findings, n.referenceRules)
	}
}

func TestReferenceDocExprDoesNotParse(t *testing.T) {
	findings, _, err := runReference(t, strings.Replace(goodReference, "up == 1", "'up == {{'", 1))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(findings) != 1 || !strings.Contains(findings[0], "reference/ActionsGatewayReferenceToo: expr does not parse") {
		t.Fatalf("want one parse finding naming the rule, got %v", findings)
	}
}

func TestReferenceDocReachingNoRuleFails(t *testing.T) {
	findings, _, err := runReference(t, "```yaml\ngroups:\n  - name: reference\n```\n")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(findings) != 1 || !strings.Contains(findings[0], "no rule found") {
		t.Fatalf("want a no-rule finding, got %v", findings)
	}
	if _, _, err := runReference(t, "no rules here\n"); err == nil {
		t.Fatal("a doc with no groups block should error, got nil")
	}
}

func TestExtraPathOfUnknownTypeErrors(t *testing.T) {
	dir := t.TempDir()
	_, _, err := run(write(t, dir, "rule.yaml", goodRule), write(t, dir, "doc.md", goodDoc),
		write(t, dir, "runbook.md", goodRunbook), []string{write(t, dir, "x.yaml", goodRule)})
	if err == nil {
		t.Fatal("want an error for a .yaml extra path, got nil")
	}
}

func TestReferenceDocSkippedBlockFails(t *testing.T) {
	second := "\n```yaml\ngroups:\n  - name: second\n    rules:\n      - alert: Second\n        expr: up == 0\n```\n"
	for name, tc := range map[string]struct {
		block string
		want  int
	}{
		"clean second block": {second, 0},
		"yml fence":          {strings.Replace(second, "```yaml", "```yml", 1), 1},
		"block not yaml":     {strings.Replace(second, "expr: up", "expr: [up", 1), 1},
		"rules key misspelt": {strings.Replace(second, "rules:", "rulez:", 1), 1},
	} {
		t.Run(name, func(t *testing.T) {
			findings, _, err := runReference(t, goodReference+tc.block)
			if err != nil {
				t.Fatalf("run: %v", err)
			}
			if len(findings) != tc.want {
				t.Fatalf("want %d finding(s), got %v", tc.want, findings)
			}
			if tc.want == 1 && !strings.Contains(findings[0], "parsed 2 of the 3 rules written in it") {
				t.Fatalf("want the count mismatch, got %v", findings)
			}
		})
	}
}
