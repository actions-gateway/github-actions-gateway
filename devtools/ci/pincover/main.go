// Command pincover fails when a version pin has no automatic updater and no
// documented reason for lacking one. The updaters and the manual list are
// described in docs/development/dependency-updates.md.
//
// A pin passes when one of these moves it:
//
//   - an updatecli.d/ file target whose matchpattern matches the pin's own line
//   - a Dependabot entry listing the pin's directory
//   - a person, because the "Deliberately manual pins" section of that page
//     names in backticks its key, the untagged image a FROM line builds on, or
//     the Dockerfile or manifest that holds it
//
// It also fails on a target whose matchpattern matches nothing in its file, or
// whose file is a workflow, which updatecli's token cannot push.
//
// Usage: pincover [-root DIR] < FILE-LIST
//
// FILE-LIST is the repo-relative paths to scan, one per line. Exits 1 on a
// finding and 2 when an input cannot be read or yields nothing to check.
package main

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	docPath        = "docs/development/dependency-updates.md"
	manualHeading  = "## Deliberately manual pins"
	dependabotPath = ".github/dependabot.yml"
	workflowDir    = ".github/workflows/"
	manifestDir    = "updatecli.d/"
	pinsEnv        = "scripts/ci/pins.env"
)

func main() {
	root := flag.String("root", ".", "repository root")
	flag.Parse()

	var files []string
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		if sc.Text() != "" {
			files = append(files, sc.Text())
		}
	}
	if err := sc.Err(); err != nil {
		fmt.Fprintln(os.Stderr, "pincover:", err)
		os.Exit(2)
	}

	res, err := check(*root, files)
	if err != nil {
		fmt.Fprintln(os.Stderr, "pincover:", err)
		os.Exit(2)
	}
	for _, f := range res.findings {
		fmt.Println(f)
	}
	fmt.Printf("pincover: %d pins and %d updatecli targets checked, %d finding(s)\n",
		res.pins, res.targets, len(res.findings))
	if len(res.findings) > 0 {
		os.Exit(1)
	}
}

type result struct {
	pins, targets int
	findings      []string
}

func (r *result) add(format string, args ...any) {
	r.findings = append(r.findings, fmt.Sprintf(format, args...))
}

// check scans files, which are relative to root. Its error means an input was
// unusable, so no verdict was reached.
func check(root string, files []string) (*result, error) {
	res := &result{}
	read := func(p string) ([]byte, error) { return os.ReadFile(filepath.Join(root, p)) }

	doc, err := read(docPath)
	if err != nil {
		return nil, err
	}
	manual, err := manualNames(string(doc))
	if err != nil {
		return nil, err
	}
	raw, err := read(dependabotPath)
	if err != nil {
		return nil, err
	}
	bot, err := parseDependabot(raw)
	if err != nil {
		return nil, err
	}

	// moved holds, per file, the byte ranges updatecli rewrites.
	moved := map[string][][]int{}
	for _, f := range files {
		if !strings.HasPrefix(f, manifestDir) || !isYAML(f) {
			continue
		}
		raw, err := read(f)
		if err != nil {
			return nil, err
		}
		targets, err := parseTargets(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		for _, t := range targets {
			res.targets++
			if strings.HasPrefix(t.file, workflowDir) {
				res.add("%s: target %s writes %s, and GitHub refuses updatecli's token any write to a workflow; hold the pin in %s", f, t.id, t.file, pinsEnv)
				continue
			}
			content, err := read(t.file)
			if err != nil {
				res.add("%s: target %s: %v", f, t.id, err)
				continue
			}
			hits := t.match.FindAllIndex(content, -1)
			if len(hits) == 0 {
				res.add("%s: target %s: matchpattern %q matches nothing in %s", f, t.id, t.match, t.file)
			}
			moved[t.file] = append(moved[t.file], hits...)
		}
	}
	if res.targets == 0 {
		return nil, errors.New("no updatecli target found under " + manifestDir)
	}

	for _, f := range files {
		if skipped(f) {
			continue
		}
		dir := "/" + strings.TrimSuffix(path.Dir(f), ".")
		base := path.Base(f)

		if base == "go.mod" {
			res.pins++
			if !bot.covers("gomod", dir) {
				res.add("%s: no gomod entry in %s lists %q", f, dependabotPath, dir)
			}
			continue
		}
		if requirementsFile.MatchString(base) {
			res.pins++
			// Dependabot reads requirements files one level below a pip directory.
			if !bot.covers("pip", dir) && !bot.covers("pip", path.Dir(dir)) {
				res.add("%s: no pip entry in %s reaches %q", f, dependabotPath, dir)
			}
			continue
		}

		dockerfile := base == "Dockerfile" || strings.HasPrefix(base, "Dockerfile.")
		script := strings.HasSuffix(f, ".sh") || strings.HasSuffix(f, ".mk") || base == "Makefile" || f == pinsEnv
		workflow := strings.HasPrefix(f, workflowDir) && isYAML(f)
		if !dockerfile && !script && !workflow && !isYAML(f) {
			continue
		}
		content, err := read(f)
		if err != nil {
			return nil, err
		}

		if dockerfile || script || workflow {
			for _, p := range assignments(content) {
				res.pins++
				if manual[p.key] || manual[p.from] || (dockerfile && manual[f]) || overlaps(moved[f], p.start, p.end) {
					continue
				}
				res.add("%s:%d: %s=%s has no updatecli target and is not in %s under %q",
					f, p.line, p.key, p.value, docPath, strings.TrimPrefix(manualHeading, "## "))
			}
		}
		switch {
		case dockerfile:
			for _, ref := range dockerfileImages(content) {
				res.pins++
				switch {
				case manual[f]:
				case ref.frontend:
					if !overlaps(moved[f], ref.start, ref.end) {
						res.add("%s: the frontend %s has no updatecli target, and Dependabot reads FROM lines only", f, ref.image)
					}
				case manual[untagged(ref.image)]:
				case !bot.covers("docker", dir):
					res.add("%s: no docker entry in %s lists %q, which pins %s", f, dependabotPath, dir, ref.image)
				}
			}
		case isYAML(f) && !workflow && !strings.HasPrefix(f, manifestDir):
			images, resource, err := manifestImages(content)
			if err != nil {
				if bytes.Contains(content, []byte("{{")) {
					continue // a Helm template is not YAML until it is rendered
				}
				return nil, fmt.Errorf("%s: %w", f, err)
			}
			for _, image := range images {
				res.pins++
				switch {
				case manual[f]:
				case !bot.covers("docker", dir):
					res.add("%s: no docker entry in %s lists %q, which pins %s", f, dependabotPath, dir, image)
				case !resource:
					res.add("%s: Dependabot skips this file, whose first document has no apiVersion and kind, so nothing moves %s", f, image)
				}
			}
		}
	}
	if res.pins == 0 {
		return nil, errors.New("the file list holds no pin")
	}
	return res, nil
}

// skipped reports paths that hold fixtures or somebody else's pins.
func skipped(f string) bool {
	return slices.Contains(strings.Split(f, "/"), "vendor") ||
		slices.Contains(strings.Split(f, "/"), "testdata") ||
		strings.HasSuffix(f, "-test.sh")
}

func isYAML(f string) bool { return strings.HasSuffix(f, ".yaml") || strings.HasSuffix(f, ".yml") }

var requirementsFile = regexp.MustCompile(`requirements.*\.txt$`)

var codeSpan = regexp.MustCompile("`([^`]+)`")

// manualNames returns every code span in the manual-pins section of doc.
func manualNames(doc string) (map[string]bool, error) {
	_, section, ok := strings.Cut(doc, manualHeading+"\n")
	if !ok {
		return nil, fmt.Errorf("%s has no %q section", docPath, manualHeading)
	}
	section, _, _ = strings.Cut(section, "\n## ")
	names := map[string]bool{}
	for _, m := range codeSpan.FindAllStringSubmatch(section, -1) {
		names[m[1]] = true
	}
	return names, nil
}

type dependabot struct {
	Updates []struct {
		Ecosystem   string   `yaml:"package-ecosystem"`
		Directory   string   `yaml:"directory"`
		Directories []string `yaml:"directories"`
	} `yaml:"updates"`
}

func parseDependabot(raw []byte) (*dependabot, error) {
	var d dependabot
	if err := yaml.Unmarshal(raw, &d); err != nil {
		return nil, fmt.Errorf("%s: %w", dependabotPath, err)
	}
	if len(d.Updates) == 0 {
		return nil, errors.New(dependabotPath + " has no updates")
	}
	return &d, nil
}

func (d *dependabot) covers(ecosystem, dir string) bool {
	for _, u := range d.Updates {
		if u.Ecosystem == ecosystem && (u.Directory == dir || slices.Contains(u.Directories, dir)) {
			return true
		}
	}
	return false
}

type target struct {
	id, file string
	match    *regexp.Regexp
}

// parseTargets reads a manifest's targets, which must all be of kind file.
func parseTargets(raw []byte) ([]target, error) {
	var m struct {
		Targets map[string]struct {
			Kind string `yaml:"kind"`
			Spec struct {
				File         string `yaml:"file"`
				MatchPattern string `yaml:"matchpattern"`
			} `yaml:"spec"`
		} `yaml:"targets"`
	}
	if err := yaml.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	var out []target
	for id, t := range m.Targets {
		if t.Kind != "file" || t.Spec.File == "" || t.Spec.MatchPattern == "" {
			return nil, fmt.Errorf("target %s: want kind file with a file and a matchpattern, which is all this check can read", id)
		}
		re, err := regexp.Compile(t.Spec.MatchPattern)
		if err != nil {
			return nil, fmt.Errorf("target %s: %w", id, err)
		}
		out = append(out, target{id, t.Spec.File, re})
	}
	if len(out) == 0 {
		return nil, errors.New("no targets")
	}
	slices.SortFunc(out, func(a, b target) int { return strings.Compare(a.id, b.id) })
	return out, nil
}

type assignment struct {
	key, value string
	// from is the variable whose default the value is, or empty.
	from             string
	line, start, end int
}

// assignment lines: shell and make (KEY=, KEY ?=, KEY :=), Dockerfile ARG and
// ENV, and a workflow's KEY: value.
var assignLine = regexp.MustCompile(`^\s*(?:(?:readonly|export|local|ARG|ENV)\s+)?([A-Z][A-Z0-9_]*_(?:VERSION|SHA256|IMAGE|UPSTREAM))\s*(?:\?=|:=|=|:\s)\s*(.*?)\s*$`)

var (
	shellDefault = regexp.MustCompile(`^\$\{([A-Z0-9_]+):-(.*)\}$`)
	pinned       = regexp.MustCompile(`\d+\.\d+|[0-9a-f]{64}`)
)

// assignments returns the lines of content that assign a literal version, image
// or checksum. A value built from another variable is not a pin of its own.
func assignments(content []byte) []assignment {
	var out []assignment
	start := 0
	for i, line := range bytes.SplitAfter(content, []byte("\n")) {
		end := start + len(line)
		if m := assignLine.FindSubmatch(line); m != nil {
			value, from := strings.Trim(string(m[2]), `"'`), ""
			if d := shellDefault.FindStringSubmatch(value); d != nil {
				from, value = d[1], d[2]
			}
			if pinned.MatchString(value) && !strings.Contains(value, "$") {
				out = append(out, assignment{string(m[1]), value, from, i + 1, start, end})
			}
		}
		start = end
	}
	return out
}

func overlaps(ranges [][]int, start, end int) bool {
	return slices.ContainsFunc(ranges, func(r []int) bool { return r[0] < end && r[1] > start })
}

type imageRef struct {
	image      string
	frontend   bool // named by a syntax directive rather than a FROM line
	start, end int
}

var (
	fromLine   = regexp.MustCompile(`(?mi)^FROM\s+(?:--platform=\S+\s+)?(\S+)`)
	syntaxLine = regexp.MustCompile(`(?m)^#\s*syntax=(\S+)`)
	// versionedImage skips a build stage, a moving tag such as :latest, and a
	// placeholder that a script substitutes.
	versionedImage = regexp.MustCompile(`@sha256:|:[^/]*\d[^/]*$`)
)

// untagged returns image without its tag and digest.
func untagged(image string) string {
	image, _, _ = strings.Cut(image, "@")
	if i := strings.LastIndex(image, ":"); i > strings.LastIndex(image, "/") {
		image = image[:i]
	}
	return image
}

func dockerfileImages(content []byte) []imageRef {
	var out []imageRef
	for _, re := range []*regexp.Regexp{syntaxLine, fromLine} {
		for _, m := range re.FindAllSubmatchIndex(content, -1) {
			if image := string(content[m[2]:m[3]]); versionedImage.MatchString(image) {
				out = append(out, imageRef{image, re == syntaxLine, m[0], m[1]})
			}
		}
	}
	return out
}

// manifestImages returns the string values of every `image:` key in content that
// names a version or a digest. resource is false when the first document is not a
// Kubernetes object, a file Dependabot does not read.
func manifestImages(content []byte) (images []string, resource bool, err error) {
	dec := yaml.NewDecoder(bytes.NewReader(content))
	for first := true; ; first = false {
		var doc any
		if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
			slices.Sort(images)
			return images, resource, nil
		} else if err != nil {
			return nil, false, err
		}
		if m, ok := doc.(map[string]any); ok && first {
			_, version := m["apiVersion"]
			_, kind := m["kind"]
			resource = version && kind
		}
		images = appendImages(images, doc)
	}
}

func appendImages(images []string, node any) []string {
	switch n := node.(type) {
	case map[string]any:
		if s, ok := n["image"].(string); ok && versionedImage.MatchString(s) && !slices.Contains(images, s) {
			images = append(images, s)
		}
		for _, v := range n {
			images = appendImages(images, v)
		}
	case []any:
		for _, v := range n {
			images = appendImages(images, v)
		}
	}
	return images
}
