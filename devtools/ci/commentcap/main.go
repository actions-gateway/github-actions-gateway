// Command commentcap fails a change that adds a line to a comment block inside a
// Go function body when that block runs over the ceiling, three lines by default.
// docs/development/code-comments.md § What enforces this gives the rule, and
// scripts/ci/check-comment-body.py chooses the files and the lines that count as
// added.
//
// A block is a run of whole-line comments on consecutive lines inside a function
// or function-literal body. Directive lines (`//go:`, `//nolint`, `//lint:`,
// `// +build`) stay in the run and are not counted.
//
// Usage:
//
//	commentcap [-limit N] [-report] < spec
//
// Each spec line is `path<TAB>lines`, where lines is `*` for a file added whole
// or a comma-separated list of added line numbers. Exits 1 on a finding, 2 when a
// spec line is malformed or a file cannot be read or parsed. -report prints every
// block over the limit in the named files and exits 0.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var directive = regexp.MustCompile(`^\s*(\+|go:|nolint|lint:)`)

// Block is one in-body comment run: its first and last line, and how many of
// its lines are prose rather than directives.
type Block struct {
	First, Last, Prose int
}

// Blocks returns the in-body comment blocks of a Go source file.
func Blocks(path string, src []byte) ([]Block, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	tf := fset.File(f.Pos())

	type span struct{ lo, hi token.Pos }
	var bodies []span
	ast.Inspect(f, func(n ast.Node) bool {
		switch fn := n.(type) {
		case *ast.FuncDecl:
			if fn.Body != nil {
				bodies = append(bodies, span{fn.Body.Lbrace, fn.Body.Rbrace})
			}
		case *ast.FuncLit:
			bodies = append(bodies, span{fn.Body.Lbrace, fn.Body.Rbrace})
		}
		return true
	})
	inBody := func(c *ast.Comment) bool {
		for _, b := range bodies {
			if c.Pos() > b.lo && c.End() <= b.hi {
				return true
			}
		}
		return false
	}

	prose := map[int]bool{}
	for _, g := range f.Comments {
		for _, c := range g.List {
			if !inBody(c) {
				continue
			}
			start := tf.Line(c.Pos())
			lineStart := tf.Offset(tf.LineStart(start))
			if strings.TrimSpace(string(src[lineStart:tf.Offset(c.Pos())])) != "" {
				continue
			}
			end := tf.Line(c.End())
			isDirective := strings.HasPrefix(c.Text, "//") &&
				directive.MatchString(strings.TrimPrefix(c.Text[2:], " "))
			for l := start; l <= end; l++ {
				prose[l] = prose[l] || !isDirective
			}
		}
	}

	lines := make([]int, 0, len(prose))
	for l := range prose {
		lines = append(lines, l)
	}
	sort.Ints(lines)
	var out []Block
	for _, l := range lines {
		if n := len(out); n > 0 && out[n-1].Last == l-1 {
			out[n-1].Last = l
		} else {
			out = append(out, Block{First: l, Last: l})
		}
		if prose[l] {
			out[len(out)-1].Prose++
		}
	}
	return out, nil
}

// Over returns the blocks longer than limit that contain an added line; a nil
// added set means the whole file was added.
func Over(blocks []Block, added map[int]bool, limit int) []Block {
	var out []Block
	for _, b := range blocks {
		if b.Prose <= limit {
			continue
		}
		for l := b.First; l <= b.Last; l++ {
			if added == nil || added[l] {
				out = append(out, b)
				break
			}
		}
	}
	return out
}

func parseSpec(line string) (string, map[int]bool, error) {
	path, lines, ok := strings.Cut(line, "\t")
	if !ok || path == "" {
		return "", nil, fmt.Errorf("malformed spec line %q", line)
	}
	if lines == "*" {
		return path, nil, nil
	}
	added := map[int]bool{}
	for _, s := range strings.Split(lines, ",") {
		if s == "" {
			continue
		}
		n, err := strconv.Atoi(s)
		if err != nil {
			return "", nil, fmt.Errorf("malformed line number %q for %s", s, path)
		}
		added[n] = true
	}
	return path, added, nil
}

func check(stdin io.Reader, limit int, report bool) (findings []string, read int, err error) {
	sc := bufio.NewScanner(stdin)
	for sc.Scan() {
		if sc.Text() == "" {
			continue
		}
		path, added, err := parseSpec(sc.Text())
		if err != nil {
			return nil, read, err
		}
		if report {
			added = nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return nil, read, err
		}
		blocks, err := Blocks(path, src)
		if err != nil {
			return nil, read, err
		}
		read++
		for _, b := range Over(blocks, added, limit) {
			findings = append(findings, fmt.Sprintf("%s:%d: in-body comment block is %d lines, over the %d-line ceiling",
				path, b.First, b.Prose, limit))
		}
	}
	return findings, read, sc.Err()
}

func run(stdin io.Reader, stdout, stderr io.Writer, limit int, report bool) int {
	findings, read, err := check(stdin, limit, report)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "commentcap:", err)
		return 2
	}
	for _, f := range findings {
		_, _ = fmt.Fprintln(stdout, f)
	}
	_, _ = fmt.Fprintf(stdout, "commentcap: %d Go file(s) read, %d in-body block(s) over %d lines\n", read, len(findings), limit)
	if len(findings) > 0 && !report {
		return 1
	}
	return 0
}

func main() {
	limit := flag.Int("limit", 3, "longest in-body comment block, in prose lines, a change may touch")
	report := flag.Bool("report", false, "print every block over the limit in the named files and exit 0")
	flag.Parse()
	os.Exit(run(os.Stdin, os.Stdout, os.Stderr, *limit, *report))
}
