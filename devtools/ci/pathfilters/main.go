// Command pathfilters extracts the path lists that
// scripts/ci/check-path-filters.sh reconciles against go.work, the repo tree,
// and each other: the dorny/paths-filter `filters:` blocks, and a workflow's
// `on.push.paths` and `on.pull_request.paths` lists.
//
// A `filters:` value is a YAML string whose contents are themselves YAML, so
// it is parsed twice, by a YAML parser both times and never by indentation:
// `|-`, flow style and an anchor are all valid spellings of the block.
//
// Usage:
//
//	pathfilters filters <workflow.yml>     # one "<filter>\t<pattern>" per line
//	pathfilters push-paths <workflow.yml>  # one path per line
//	pathfilters pr-paths <workflow.yml>    # one path per line
//	pathfilters push-branches <workflow.yml> # one branch pattern per line, `**` for every branch
//	pathfilters jobs <workflow.yml>        # one "<job id>\t<needs entry>" per line
//	pathfilters match <workflow.yml>       # the stdin paths any `filters:` pattern matches
//	pathfilters events <workflow.yml>      # "<kind>\t<value>" rows; see writeEvents
//
// Output is in document order, which is what the caller's `sort` and its
// set comparisons expect.
package main

import (
	"bufio"
	"fmt"
	"os"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintf(os.Stderr, "usage: %s filters|push-paths|pr-paths|push-branches|jobs|match|events <workflow.yml>\n", os.Args[0])
		os.Exit(2)
	}
	mode, path := os.Args[1], os.Args[2]

	root, err := parseFile(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "pathfilters: %v\n", err)
		os.Exit(1)
	}

	out := bufio.NewWriter(os.Stdout)
	switch mode {
	case "filters":
		err = writeFilters(out, root)
	case "push-paths":
		err = writeTrigger(out, root, "push", "paths")
	case "pr-paths":
		err = writeTrigger(out, root, "pull_request", "paths")
	case "push-branches":
		err = writePushBranches(out, root)
	case "jobs":
		err = writeJobs(out, root)
	case "match":
		err = writeMatches(out, os.Stdin, root)
	case "events":
		err = writeEvents(out, root)
	default:
		fmt.Fprintf(os.Stderr, "pathfilters: unknown mode %q\n", mode)
		os.Exit(2)
	}
	if err == nil {
		err = out.Flush()
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "pathfilters: %s: %v\n", path, err)
		os.Exit(1)
	}
}

// parseFile reads a workflow and returns its root mapping node, or nil for an
// empty document.
func parseFile(path string) (*yaml.Node, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return contentRoot(&doc), nil
}

// contentRoot unwraps a document node to the value it holds.
func contentRoot(n *yaml.Node) *yaml.Node {
	if n == nil {
		return nil
	}
	if n.Kind == yaml.DocumentNode {
		if len(n.Content) == 0 {
			return nil
		}
		return n.Content[0]
	}
	return n
}

// mapValue returns the value node for key in a mapping, or nil.
func mapValue(n *yaml.Node, key string) *yaml.Node {
	if n == nil || n.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return n.Content[i+1]
		}
	}
	return nil
}

// scalars flattens a node to its string values: a sequence yields each entry, a
// lone scalar yields itself, an alias yields whatever its anchor holds, and a
// nested sequence is flattened in place. dorny/paths-filter accepts all four in
// a filter's pattern list: it loads the block with js-yaml, which resolves
// aliases, and flattens nested arrays recursively (src/filter.ts
// parseFilterItemYaml at v4.0.3, ceb8a2b8), which is what makes its documented
// `- *shared` spelling work. Dropping an alias here would hide its patterns
// from every assertion that reads them.
func scalars(n *yaml.Node) []string {
	if n == nil {
		return nil
	}
	switch n.Kind {
	case yaml.ScalarNode:
		return []string{n.Value}
	case yaml.AliasNode:
		return scalars(n.Alias)
	case yaml.SequenceNode:
		var out []string
		for _, c := range n.Content {
			out = append(out, scalars(c)...)
		}
		return out
	default:
		return nil
	}
}

// writeJobs emits one line per job, "<job id>\t<needs entry>", with an empty
// second field for a job that needs nothing. `needs` accepts a lone scalar as
// well as a sequence, and scalars already flattens both, which is the whole
// reason this reuses that helper rather than reading the key by hand.
func writeJobs(w *bufio.Writer, root *yaml.Node) error {
	jobs := mapValue(root, "jobs")
	if jobs == nil || jobs.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(jobs.Content); i += 2 {
		id, body := jobs.Content[i], jobs.Content[i+1]
		needs := scalars(mapValue(body, "needs"))
		if len(needs) == 0 {
			if _, err := fmt.Fprintf(w, "%s\t\n", id.Value); err != nil {
				return err
			}
			continue
		}
		for _, n := range needs {
			if _, err := fmt.Fprintf(w, "%s\t%s\n", id.Value, n); err != nil {
				return err
			}
		}
	}
	return nil
}

// filterBlocks collects the scalar value of every `filters` key in the tree, in
// document order. The key sits under a step's `with:`, at a nesting depth that
// varies by workflow, so the whole document is walked rather than a fixed path.
func filterBlocks(n *yaml.Node, acc *[]string) {
	if n == nil {
		return
	}
	if n.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			if k.Value == "filters" && v.Kind == yaml.ScalarNode {
				*acc = append(*acc, v.Value)
			}
			filterBlocks(v, acc)
		}
		return
	}
	for _, c := range n.Content {
		filterBlocks(c, acc)
	}
}

// writeFilters prints one "<filter>\t<pattern>" row per pattern.
func writeFilters(out *bufio.Writer, root *yaml.Node) error {
	var blocks []string
	filterBlocks(root, &blocks)
	for _, block := range blocks {
		var inner yaml.Node
		if err := yaml.Unmarshal([]byte(block), &inner); err != nil {
			return fmt.Errorf("filters block is not valid YAML: %w", err)
		}
		m := contentRoot(&inner)
		if m == nil || m.Kind != yaml.MappingNode {
			continue
		}
		for i := 0; i+1 < len(m.Content); i += 2 {
			name := m.Content[i].Value
			for _, pattern := range scalars(m.Content[i+1]) {
				if _, err := fmt.Fprintf(out, "%s\t%s\n", name, pattern); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// writePushBranches prints the branch patterns a push must match to start the
// workflow. It prints `**` when nothing narrows the trigger to some branches or
// to tags, and for `branches-ignore`, which can still let any branch through.
func writePushBranches(out *bufio.Writer, root *yaml.Node) error {
	on := mapValue(root, "on")
	push := mapValue(on, "push")
	switch {
	case mapValue(push, "branches") != nil:
		return writeTrigger(out, root, "push", "branches")
	case push == nil && !slices.Contains(scalars(on), "push"):
		return nil
	case mapValue(push, "tags") != nil && mapValue(push, "branches-ignore") == nil:
		return nil
	}
	_, err := fmt.Fprintln(out, "**")
	return err
}

// writeEvents prints what decides which events run which jobs, as
// "<kind>\t<value>" rows:
//
//	name       the workflow's `name:`
//	event      an event in `on:`
//	watches    an `on.workflow_run.workflows` entry
//	filter-if  the `if:` of a step holding a `filters:` block, empty when it has none
//	job-if     a job's `if:`
func writeEvents(out *bufio.Writer, root *yaml.Node) error {
	var rows [][2]string
	add := func(kind string, values ...string) {
		for _, v := range values {
			// A folded condition spans lines, and a row is one line.
			rows = append(rows, [2]string{kind, strings.Join(strings.Fields(v), " ")})
		}
	}
	add("name", scalars(mapValue(root, "name"))...)
	on := mapValue(root, "on")
	if on != nil && on.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(on.Content); i += 2 {
			add("event", on.Content[i].Value)
		}
	} else {
		add("event", scalars(on)...)
	}
	add("watches", scalars(mapValue(mapValue(on, "workflow_run"), "workflows"))...)
	if jobs := mapValue(root, "jobs"); jobs != nil && jobs.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(jobs.Content); i += 2 {
			job := jobs.Content[i+1]
			add("job-if", scalars(mapValue(job, "if"))...)
			steps := mapValue(job, "steps")
			if steps == nil {
				continue
			}
			for _, step := range steps.Content {
				if mapValue(mapValue(step, "with"), "filters") == nil {
					continue
				}
				add("filter-if", strings.Join(scalars(mapValue(step, "if")), ""))
			}
		}
	}
	for _, r := range rows {
		if _, err := fmt.Fprintf(out, "%s\t%s\n", r[0], r[1]); err != nil {
			return err
		}
	}
	return nil
}

// writeTrigger prints the `on.<event>.<key>` entries, one per line.
//
// The `on` key stays a string: gopkg.in/yaml.v3 resolves only true/True/TRUE
// as booleans, not the YAML 1.1 `on`/`yes` spellings that would turn this
// lookup into a miss.
func writeTrigger(out *bufio.Writer, root *yaml.Node, event, key string) error {
	for _, p := range scalars(mapValue(mapValue(mapValue(root, "on"), event), key)) {
		if _, err := fmt.Fprintln(out, p); err != nil {
			return err
		}
	}
	return nil
}
