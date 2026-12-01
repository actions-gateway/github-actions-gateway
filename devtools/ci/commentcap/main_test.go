package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// comment returns n whole-line comments indented for a function body.
func comment(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		b.WriteString("\t// line\n")
	}
	return b.String()
}

// fn wraps body in a function whose body starts on line 4.
func fn(body string) string {
	return "package p\n\nfunc f() {\n" + body + "\tprintln()\n}\n"
}

func lines(from, to int) map[int]bool {
	m := map[int]bool{}
	for l := from; l <= to; l++ {
		m[l] = true
	}
	return m
}

func over(t *testing.T, src string, added map[int]bool) []Block {
	t.Helper()
	blocks, err := Blocks("x.go", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	return Over(blocks, added, 3)
}

func TestOver(t *testing.T) {
	tests := []struct {
		name  string
		src   string
		added map[int]bool
		want  int
	}{
		{"an added four-line in-body block fails", fn(comment(4)), lines(4, 7), 1},
		{"an added three-line in-body block passes", fn(comment(3)), lines(4, 6), 0},
		{"a new file with a four-line block fails", fn(comment(4)), nil, 1},
		{"an untouched long block passes", fn(comment(8)), lines(12, 12), 0},
		{"a one-line edit inside a long block fails", fn(comment(8)), lines(9, 9), 1},
		{"an edit to the code beside a long block passes", fn(comment(8)), lines(3, 3), 0},
		{"a long doc comment above a function passes",
			"package p\n\n" + strings.ReplaceAll(comment(8), "\t", "") + "func f() {}\n", nil, 0},
		{"a long block at package level passes",
			"package p\n\nvar x = 1\n\n" + strings.ReplaceAll(comment(8), "\t", "") + "var y = 2\n", nil, 0},
		{"a blank line splits two short blocks", fn(comment(3) + "\n" + comment(3)), nil, 0},
		{"directive lines are not counted",
			fn(comment(3) + "\t//nolint:errcheck\n\t//go:noinline\n"), nil, 0},
		{"a trailing comment does not join the block below",
			fn("\tx := 1 // trailing\n" + comment(3) + "\t_ = x\n"), nil, 0},
		{"a block inside a function literal is in-body",
			"package p\n\nvar f = func() {\n" + comment(4) + "\tprintln()\n}\n", nil, 1},
		{"a multi-line block comment counts each line",
			fn("\t/* one\n\ttwo\n\tthree\n\tfour */\n"), nil, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := over(t, tt.src, tt.added); len(got) != tt.want {
				t.Errorf("got %d finding(s) %+v, want %d", len(got), got, tt.want)
			}
		})
	}
}

func TestBlocksPosition(t *testing.T) {
	blocks, err := Blocks("x.go", []byte(fn(comment(5))))
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 1 || blocks[0] != (Block{First: 4, Last: 8, Prose: 5}) {
		t.Errorf("got %+v, want one block at 4-8 with 5 prose lines", blocks)
	}
}

func TestRun(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "x.go")
	if err := os.WriteFile(path, []byte(fn(comment(4))), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name   string
		spec   string
		report bool
		want   int
		out    string
	}{
		{"a touched long block exits 1", path + "\t5\n", false, 1, "x.go:4: in-body comment block is 4 lines"},
		{"an untouched one exits 0", path + "\t9\n", false, 0, "1 Go file(s) read, 0 in-body"},
		{"report mode lists it and exits 0", path + "\t9\n", true, 0, "x.go:4:"},
		{"a malformed spec exits 2", path + "\n", false, 2, ""},
		{"a missing file exits 2", filepath.Join(dir, "gone.go") + "\t*\n", false, 2, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			if got := run(strings.NewReader(tt.spec), &out, &errOut, 3, tt.report); got != tt.want {
				t.Errorf("exit %d, want %d; stdout %q stderr %q", got, tt.want, out.String(), errOut.String())
			}
			if !strings.Contains(out.String(), tt.out) {
				t.Errorf("stdout %q lacks %q", out.String(), tt.out)
			}
		})
	}
	unparsable := filepath.Join(dir, "bad.go")
	if err := os.WriteFile(unparsable, []byte("package p\nfunc {"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if got := run(strings.NewReader(unparsable+"\t*\n"), &out, &errOut, 3, false); got != 2 {
		t.Errorf("unparsable file: exit %d, want 2", got)
	}
}
