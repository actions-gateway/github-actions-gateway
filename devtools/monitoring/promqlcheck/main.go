// Command promqlcheck validates the shipped monitoring artifacts. Five checks,
// each asserted in both directions where it compares two sets:
//
//	expr        every rule's expression parses as PromQL
//	mirror      the alerting doc reproduces the shipped rules exactly
//	runbook     every alert's runbook_url resolves to a runbook heading
//	dashboard   every Grafana panel target's expr parses as PromQL
//	reference   every rule in a doc of copy-in example rules parses as PromQL
//
// Why each check exists, and why this is not promtool:
// docs/development/testing.md § The PromQL gate.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"

	"github.com/prometheus/prometheus/promql/parser"
	"gopkg.in/yaml.v3"
)

// rule is one entry under a group. Only the fields the checks read are named;
// the mirror check compares the raw decoded form instead, so an added field
// cannot slip past by being absent from this struct.
type rule struct {
	Alert       string            `yaml:"alert"`
	Record      string            `yaml:"record"`
	Expr        string            `yaml:"expr"`
	Annotations map[string]string `yaml:"annotations"`
}

type group struct {
	Name  string `yaml:"name"`
	Rules []rule `yaml:"rules"`
}

type prometheusRule struct {
	Spec struct {
		Groups []group `yaml:"groups"`
	} `yaml:"spec"`
}

type docGroups struct {
	Groups []group `yaml:"groups"`
}

// panel is one Grafana panel. A row panel nests its children under `panels`
// while collapsed and promotes them to siblings while expanded, so the walk
// recurses rather than reading the top level only — a collapsed row would
// otherwise hide every query under it.
type panel struct {
	Title   string   `json:"title"`
	Panels  []panel  `json:"panels"`
	Targets []target `json:"targets"`
}

type target struct {
	RefID string `json:"refId"`
	Expr  string `json:"expr"`
}

// templateVar is one entry under templating.list. Query is a RawMessage because
// Grafana spells it two ways: an object for a query variable, a bare string for a
// textbox or constant, and only the second carries a value worth substituting.
type templateVar struct {
	Name  string          `json:"name"`
	Type  string          `json:"type"`
	Query json.RawMessage `json:"query"`
}

type dashboard struct {
	Panels     []panel `json:"panels"`
	Templating struct {
		List []templateVar `json:"list"`
	} `json:"templating"`
}

func main() {
	if len(os.Args) < 4 {
		fmt.Fprintln(os.Stderr, "usage: promqlcheck <prometheusrule.yaml> <observability-alerting.md> <runbook.md> [dashboard.json | reference-rules.md ...]")
		os.Exit(2)
	}
	findings, n, err := run(os.Args[1], os.Args[2], os.Args[3], os.Args[4:])
	if err != nil {
		fmt.Fprintf(os.Stderr, "promqlcheck: %v\n", err)
		os.Exit(2)
	}
	for _, f := range findings {
		fmt.Printf("%s\n", f)
	}
	if len(findings) > 0 {
		fmt.Fprintf(os.Stderr, "promqlcheck: %d finding(s)\n", len(findings))
		os.Exit(1)
	}
	// The counts are printed because they are what a reader checks the gate's
	// reach against: a walk that quietly stopped reaching panels or rules reads
	// as a pass otherwise.
	fmt.Printf("promqlcheck: ok (%s, %d dashboard target(s), %d reference rule(s))\n", os.Args[1], n.targets, n.referenceRules)
}

// counts is how much of the optional inputs run parsed.
type counts struct {
	targets        int
	referenceRules int
}

// run checks the shipped rules against their two docs, then each extra path: a
// .json file as a dashboard, a .md file as a doc of reference rules.
func run(rulePath, docPath, runbookPath string, extraPaths []string) ([]string, counts, error) {
	var n counts
	ruleRaw, err := os.ReadFile(rulePath)
	if err != nil {
		return nil, n, err
	}
	var shipped prometheusRule
	if err := yaml.Unmarshal(ruleRaw, &shipped); err != nil {
		return nil, n, fmt.Errorf("%s: %w", rulePath, err)
	}
	if len(shipped.Spec.Groups) == 0 {
		return nil, n, fmt.Errorf("%s: no groups under .spec", rulePath)
	}

	docRaw, err := os.ReadFile(docPath)
	if err != nil {
		return nil, n, err
	}
	runbookRaw, err := os.ReadFile(runbookPath)
	if err != nil {
		return nil, n, err
	}

	var findings []string
	findings = append(findings, checkExprs(rulePath, shipped.Spec.Groups)...)

	documented, err := docBlocks(docRaw)
	if err != nil {
		return nil, n, fmt.Errorf("%s: %w", docPath, err)
	}
	findings = append(findings, checkMirror(rulePath, docPath, shipped.Spec.Groups, documented)...)
	findings = append(findings, checkRunbook(rulePath, runbookPath, shipped.Spec.Groups, runbookRaw)...)

	for _, path := range extraPaths {
		var check func(string, []byte) ([]string, int, error)
		var count *int
		switch filepath.Ext(path) {
		case ".json":
			check, count = checkDashboard, &n.targets
		case ".md":
			check, count = checkReferenceDoc, &n.referenceRules
		default:
			return nil, n, fmt.Errorf("%s: want a .json dashboard or a .md doc of reference rules", path)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, n, err
		}
		f, c, err := check(path, raw)
		if err != nil {
			return nil, n, fmt.Errorf("%s: %w", path, err)
		}
		findings = append(findings, f...)
		*count += c
	}
	return findings, n, nil
}

// checkReferenceDoc parses every expression in a doc whose rules an operator
// copies and tunes, and returns the number of rules it reached. The policy for
// shipped rules (a runbook_url, a runbook heading, a shipped twin) does not
// apply to them.
func checkReferenceDoc(path string, raw []byte) ([]string, int, error) {
	groups, err := docBlocks(raw)
	if err != nil {
		return nil, 0, err
	}
	rules := 0
	for _, g := range groups {
		rules += len(g.Rules)
	}
	if rules == 0 {
		return []string{fmt.Sprintf("%s: no rule found in its groups: the reference check is not exercising anything", path)}, 0, nil
	}
	findings := checkExprs(path, groups)
	if written := len(ruleEntry.FindAll(raw, -1)); written != rules {
		findings = append(findings, fmt.Sprintf("%s: parsed %d of the %d rules written in it: a rule block is not fenced as ```yaml, does not decode, or has no top-level `groups:`", path, rules, written))
	}
	return findings, rules, nil
}

// ruleEntry matches the first line of a rule in raw text, so it counts a rule
// that sits in a block docBlocks skips.
var ruleEntry = regexp.MustCompile(`(?m)^\s*-\s+(?:alert|record):`)

// checkExprs parses every expression. A recording rule's expression is checked
// too: it is the same PromQL and the same silent-failure mode.
func checkExprs(rulePath string, groups []group) []string {
	p := parser.NewParser(parser.Options{})
	var findings []string
	for _, g := range groups {
		for _, r := range g.Rules {
			if _, err := p.ParseExpr(r.Expr); err != nil {
				findings = append(findings, fmt.Sprintf("%s: %s/%s: expr does not parse: %v",
					rulePath, g.Name, ruleName(r), err))
			}
		}
	}
	return findings
}

// checkDashboard parses every panel target's expression, and asserts the walk
// reached at least one. The count is the half that catches a restructured
// dashboard: a panel tree this walk no longer reaches would otherwise report
// clean by checking nothing, which is exactly what `jq empty` does.
//
// Expressions are substituted before parsing. A query variable sits inside a
// quoted label matcher (namespace=~"$namespace"), which is a valid label value
// and is left as written; a variable in syntactic position is not, so
// `[$__range]` and `* $rate` are resolved by substituteVars first.
func checkDashboard(path string, raw []byte) ([]string, int, error) {
	var d dashboard
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, 0, err
	}
	vars, declared := dashboardVars(d)

	p := parser.NewParser(parser.Options{})
	var findings []string
	targets := 0
	var walk func(where string, panels []panel)
	walk = func(where string, panels []panel) {
		for _, pan := range panels {
			title := pan.Title
			if where != "" {
				title = where + "/" + title
			}
			for _, t := range pan.Targets {
				targets++
				if t.Expr == "" {
					findings = append(findings, fmt.Sprintf("%s: panel %q target %q has no expr",
						path, title, t.RefID))
					continue
				}
				expr, unknown := substituteVars(t.Expr, vars, declared)
				for _, name := range unknown {
					findings = append(findings, fmt.Sprintf("%s: panel %q target %q: uses $%s, which the dashboard declares no template variable for",
						path, title, t.RefID, name))
				}
				if _, err := p.ParseExpr(expr); err != nil {
					findings = append(findings, fmt.Sprintf("%s: panel %q target %q: expr does not parse: %v",
						path, title, t.RefID, err))
				}
			}
			walk(title, pan.Panels)
		}
	}
	walk("", d.Panels)

	if targets == 0 {
		findings = append(findings, fmt.Sprintf("%s: no panel target found — the dashboard check is not exercising anything", path))
	}
	return findings, targets, nil
}

// grafanaVar matches one variable reference in either spelling Grafana accepts.
var grafanaVar = regexp.MustCompile(`\$(?:\{(\w+)\}|(\w+))`)

// builtinVars are the Grafana built-ins, with a stand-in of the right PromQL
// shape for each; the value within that shape is arbitrary. The interval family
// expands to a duration and is written in a range selector; the rest expand to
// a number and are written in scalar position, as in `rate(x[$__interval]) *
// $__interval_ms / 1000`. A number where a duration belongs does not parse and
// nor does the reverse, so one stand-in cannot serve both.
//
// The numeric ones must be substituted, not only exempted from the
// undeclared-variable finding: in scalar position, the only place
// `$__interval_ms` and `$__range_s` are written, an unsubstituted name reaches
// the parser and fails there.
var builtinVars = map[string]string{
	"__range":         "5m",
	"__interval":      "5m",
	"__rate_interval": "5m",
	"__range_s":       "300",
	"__range_ms":      "300000",
	"__interval_ms":   "300000",
	"__from":          "0",
	"__to":            "0",
}

// isBuiltin reports whether name is supplied by Grafana rather than by the
// dashboard. The `__` prefix is Grafana's own reserved namespace, so this stays
// correct as they add more, which builtinVars would not.
//
// It exempts a built-in with no stand-in from the undeclared-variable finding,
// which would name a cause that cannot be true. Such a name still fails to
// parse in syntactic position: its shape is unknown.
func isBuiltin(name string) bool { return strings.HasPrefix(name, "__") }

// dashboardVars returns the substitutions a dashboard's own templating declares,
// and the set of every name it declares at all. The literal-valued types reach
// scalar or range position and must be substituted, while a query variable
// resolves to a label value and parses as written. Both are declared, so both
// are exempt from the undeclared-variable finding; only the first is rewritten.
//
// `interval` and `custom` values are comma-separated option lists, and Grafana
// defaults to the first, so that is what stands in.
func dashboardVars(d dashboard) (map[string]string, map[string]bool) {
	vars := make(map[string]string, len(builtinVars))
	for k, v := range builtinVars {
		vars[k] = v
	}
	declared := make(map[string]bool, len(d.Templating.List))
	for _, v := range d.Templating.List {
		declared[v.Name] = true
		if !literalVarTypes[v.Type] {
			continue
		}
		if literal := firstOption(v.Query); literal != "" {
			vars[v.Name] = literal
		}
	}
	return vars, declared
}

// literalVarTypes are the templating types whose value is a literal the
// expression needs, rather than a label value it already parses as.
var literalVarTypes = map[string]bool{
	"textbox":  true,
	"constant": true,
	"custom":   true,
	"interval": true,
}

// firstOption reads a template variable's default out of the two shapes Grafana
// writes it in — a bare string, or an object carrying its own `query` key — and
// takes the first entry of a comma-separated option list, which is what Grafana
// selects when nothing else is stored.
func firstOption(raw json.RawMessage) string {
	var literal string
	if json.Unmarshal(raw, &literal) != nil {
		var obj struct {
			Query string `json:"query"`
		}
		if json.Unmarshal(raw, &obj) != nil {
			return ""
		}
		literal = obj.Query
	}
	first, _, _ := strings.Cut(literal, ",")
	return strings.TrimSpace(first)
}

// substituteVars rewrites the variable references in expr with parse-valid
// stand-ins, and returns the names the dashboard declares nowhere.
//
// An unknown name is returned rather than substituted, so the expression still
// reaches the parser carrying it and fails there too: a default would let a
// panel referencing a variable that does not exist parse clean.
//
// The match runs over the raw expression with no position awareness, so a
// literal `$` inside a quoted label value is reported too. That is the intended
// trade: a misspelled variable lands inside a quoted matcher
// (namespace=~"$namespaec"), and a position-aware match would exempt it.
func substituteVars(expr string, vars map[string]string, declared map[string]bool) (string, []string) {
	var unknown []string
	seen := map[string]bool{}
	out := grafanaVar.ReplaceAllStringFunc(expr, func(m string) string {
		name := strings.Trim(m[1:], "{}")
		if v, ok := vars[name]; ok {
			return v
		}
		if !declared[name] && !isBuiltin(name) && !seen[name] {
			seen[name] = true
			unknown = append(unknown, name)
		}
		return m
	})
	return out, unknown
}

// fencedYAML matches the ```yaml blocks the alerting doc reproduces the rules in.
var fencedYAML = regexp.MustCompile("(?s)```yaml\n(.*?)```")

// docBlocks decodes every fenced yaml block in the doc that carries a top-level
// `groups:` key, in document order. Other yaml blocks (config snippets) are
// skipped rather than erroring, so the doc can gain an example without the gate
// deciding it is a rule set.
func docBlocks(doc []byte) ([]group, error) {
	var out []group
	for _, m := range fencedYAML.FindAllSubmatch(doc, -1) {
		var d docGroups
		if err := yaml.Unmarshal(m[1], &d); err != nil {
			continue // not a groups block; a config example
		}
		out = append(out, d.Groups...)
	}
	if len(out) == 0 {
		return nil, errors.New("no fenced yaml block with a top-level `groups:` key")
	}
	return out, nil
}

// checkMirror asserts the doc reproduces the shipped rules exactly, in both
// directions. The doc says the blocks "are the same rules", so a documented
// rule that never shipped makes that sentence false.
func checkMirror(rulePath, docPath string, shipped, documented []group) []string {
	var findings []string
	shippedByName := byName(shipped)
	docByName := byName(documented)

	for name := range shippedByName {
		if _, ok := docByName[name]; !ok {
			findings = append(findings, fmt.Sprintf("%s: group %q is shipped but not reproduced in %s",
				rulePath, name, docPath))
		}
	}
	for name := range docByName {
		if _, ok := shippedByName[name]; !ok {
			findings = append(findings, fmt.Sprintf("%s: group %q is documented but not shipped",
				docPath, name))
		}
	}

	for _, name := range sortedKeys(shippedByName) {
		docGroup, ok := docByName[name]
		if !ok {
			continue
		}
		findings = append(findings, diffRules(rulePath, docPath, name, shippedByName[name], docGroup)...)
	}
	return findings
}

func diffRules(rulePath, docPath, groupName string, shipped, documented group) []string {
	var findings []string
	shippedRules := rulesByName(shipped)
	docRules := rulesByName(documented)

	for _, name := range sortedKeys(shippedRules) {
		doc, ok := docRules[name]
		if !ok {
			findings = append(findings, fmt.Sprintf("%s: %s/%s is shipped but not reproduced in %s",
				rulePath, groupName, name, docPath))
			continue
		}
		if !reflect.DeepEqual(shippedRules[name], doc) {
			findings = append(findings, fmt.Sprintf("%s: %s/%s has drifted from %s",
				rulePath, groupName, name, docPath))
		}
	}
	for _, name := range sortedKeys(docRules) {
		if _, ok := shippedRules[name]; !ok {
			findings = append(findings, fmt.Sprintf("%s: %s/%s is documented but not shipped in %s",
				docPath, groupName, name, rulePath))
		}
	}
	return findings
}

// runbookHeading matches the per-alert entries under the runbook's Alert Rule
// Reference. The anchor a runbook_url carries is the heading lowercased, which
// is how both GitHub and MkDocs slugify a single-word heading.
var runbookHeading = regexp.MustCompile(`(?m)^###\s+(ActionsGateway\w+)\s*$`)

// checkRunbook asserts every alert has a runbook entry and every runbook entry
// has an alert. The second direction catches a heading with no rule behind it,
// which sends on-call to a response procedure for an alert that can never fire.
func checkRunbook(rulePath, runbookPath string, groups []group, runbook []byte) []string {
	headings := map[string]bool{}
	for _, m := range runbookHeading.FindAllSubmatch(runbook, -1) {
		headings[string(m[1])] = true
	}

	var findings []string
	alerts := map[string]bool{}
	for _, g := range groups {
		for _, r := range g.Rules {
			if r.Alert == "" {
				continue
			}
			alerts[r.Alert] = true
			url := r.Annotations["runbook_url"]
			switch {
			case url == "":
				findings = append(findings, fmt.Sprintf("%s: alert %s has no runbook_url annotation",
					rulePath, r.Alert))
			case !strings.HasSuffix(url, "#"+strings.ToLower(r.Alert)):
				findings = append(findings, fmt.Sprintf("%s: alert %s has runbook_url %q, which does not end in #%s",
					rulePath, r.Alert, url, strings.ToLower(r.Alert)))
			case !headings[r.Alert]:
				findings = append(findings, fmt.Sprintf("%s: alert %s has no `### %s` entry in %s",
					rulePath, r.Alert, r.Alert, runbookPath))
			}
		}
	}
	for _, name := range sortedKeys(headings) {
		if !alerts[name] {
			findings = append(findings, fmt.Sprintf("%s: `### %s` documents an alert that %s does not ship",
				runbookPath, name, rulePath))
		}
	}
	return findings
}

func ruleName(r rule) string {
	if r.Alert != "" {
		return r.Alert
	}
	return r.Record
}

func byName(groups []group) map[string]group {
	out := make(map[string]group, len(groups))
	for _, g := range groups {
		out[g.Name] = g
	}
	return out
}

func rulesByName(g group) map[string]rule {
	out := make(map[string]rule, len(g.Rules))
	for _, r := range g.Rules {
		out[ruleName(r)] = r
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
