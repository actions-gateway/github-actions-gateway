package main

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const target1 = `
targets:
  pins:
    kind: file
    spec:
      file: scripts/ci/pins.env
      matchpattern: '(TOOL_VERSION=)v\d+\.\d+\.\d+'
      replacepattern: '${1}{{ source "tool" }}'
  frontend:
    kind: file
    spec:
      file: Dockerfile
      matchpattern: '(# syntax=docker/dockerfile:)\S+'
`

// covered is a tree in which every pin has an updater or a reason.
func covered() map[string]string {
	return map[string]string{
		docPath: "# Pins\n\n" + manualHeading + "\n\n- **`NODE_IMAGE`** and `test/nfs/server.yaml`, in `scripts/e2e/up.sh`\n- `run/Dockerfile`\n- `ghcr.io/own/base`\n\n## Next\n\n`OTHER_VERSION`\n",
		dependabotPath: `
updates:
  - {package-ecosystem: gomod, directories: ["/api"]}
  - {package-ecosystem: docker, directories: ["/", "/deploy/app"]}
  - {package-ecosystem: pip, directory: "/"}
`,
		"updatecli.d/tool.yaml":       target1,
		"scripts/ci/pins.env":         "# a comment\nTOOL_VERSION=v1.2.3\n",
		"api/go.mod":                  "module x\n",
		"requirements-docs.txt":       "mkdocs==1.6.1\n",
		"sub/requirements.txt":        "x==1.0\n",
		"Dockerfile":                  "# syntax=docker/dockerfile:1.7@sha256:aa\nFROM golang:1.27 AS build\nFROM build\nFROM scratch\n",
		"run/Dockerfile":              "# syntax=docker/dockerfile:1.7@sha256:aa\nFROM own/runner:2.1\nARG HELM_VERSION=v4.3.1\n",
		"run2/Dockerfile":             "FROM ghcr.io/own/base:2.1-2@sha256:aa\n",
		"deploy/app/deployment.yaml":  "apiVersion: v1\nkind: Pod\nspec:\n  containers:\n  - image: redis:8.0\n",
		"test/nfs/server.yaml":        "apiVersion: v1\nkind: Pod\nspec:\n  containers:\n  - image: nfs:1.4\n",
		"test/ca/deployment.yaml":     "apiVersion: v1\nkind: Pod\nimage: registry.k8s.io/autoscaler:CA_VERSION\n",
		".github/workflows/e2e.yml":   "jobs:\n  e2e:\n    env:\n      NODE_IMAGE: node:v1.35.5\n      IMG_VERSION: ${{ github.sha }}\n",
		"scripts/e2e/up.sh":           "MY_NODE_IMAGE=\"${NODE_IMAGE:-node:v1.35.5}\"\nTAG_IMAGE=\"app:${TOOL_VERSION}\"\nX_VERSION=\"$(x --version)\"\n",
		"charts/x/templates/d.yaml":   "{{- if .Values.a }}\nimage: {{ .Values.b }}\n{{- end }}\n",
		"scripts/e2e/up-test.sh":      "STUB_VERSION=v9.9.9\n",
		"vendor/y/go.mod":             "module y\n",
		"cmd/x/testdata/fixture.yaml": "apiVersion: v1\nkind: Pod\nimage: z:1.0\n",
	}
}

func run(t *testing.T, tree map[string]string) (*result, error) {
	t.Helper()
	root := t.TempDir()
	for name, body := range tree {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return check(root, slices.Sorted(maps.Keys(tree)))
}

func TestCoveredTreePasses(t *testing.T) {
	res, err := run(t, covered())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.findings) > 0 {
		t.Fatalf("findings on a covered tree:\n%s", strings.Join(res.findings, "\n"))
	}
	// TOOL_VERSION, one go.mod, two requirements files, two pins in one
	// Dockerfile, three in the next and one in the last, two manifest images, and the node image
	// in a workflow and a script.
	if res.pins != 14 || res.targets != 2 {
		t.Errorf("checked %d pins and %d targets, want 14 and 2", res.pins, res.targets)
	}
}

func TestFindings(t *testing.T) {
	tests := map[string]struct {
		file, body string
		want       string
	}{
		"pins.env key with no target":        {"scripts/ci/pins.env", "TOOL_VERSION=v1.2.3\nNEW_VERSION=1.0.0\n", "scripts/ci/pins.env:2: NEW_VERSION=1.0.0"},
		"checksum with no target":            {"scripts/ci/pins.env", "TOOL_VERSION=v1.2.3\nTOOL_SHA256=" + strings.Repeat("ab", 32) + "\n", "TOOL_SHA256="},
		"name documented in another section": {"scripts/ci/pins.env", "TOOL_VERSION=v1.2.3\nOTHER_VERSION=1.0\n", "OTHER_VERSION=1.0"},
		"script fallback":                    {"scripts/e2e/up.sh", "CNI_VERSION=${CNI_VERSION:-v3.31.5}\n", "scripts/e2e/up.sh:1: CNI_VERSION=v3.31.5"},
		"make default":                       {"cmd/gmc/Makefile", "CERT_VERSION ?= v1.20.2\n", "CERT_VERSION=v1.20.2"},
		"dockerfile ARG":                     {"Dockerfile", "FROM golang:1.27\nARG HELM_VERSION=v4.3.1\n", "HELM_VERSION=v4.3.1"},
		"workflow env":                       {".github/workflows/e2e.yml", "env:\n  LINT_VERSION: 1.37.1\n", "LINT_VERSION=1.37.1"},
		"matchpattern that stopped matching": {"scripts/ci/pins.env", "TOOL_VERSION=1.2.3\n", `matches nothing in scripts/ci/pins.env`},
		"target in a workflow":               {"updatecli.d/tool.yaml", target1 + "  wf: {kind: file, spec: {file: .github/workflows/e2e.yml, matchpattern: 'node'}}\n", "target wf writes .github/workflows/e2e.yml"},
		"target file missing":                {"updatecli.d/tool.yaml", target1 + "  gone: {kind: file, spec: {file: gone.sh, matchpattern: 'x'}}\n", "target gone: open"},
		"go module":                          {"devtools/go.mod", "module d\n", `no gomod entry in .github/dependabot.yml lists "/devtools"`},
		"requirements two levels down":       {"a/b/requirements.txt", "x==1\n", `no pip entry in .github/dependabot.yml reaches "/a/b"`},
		"dockerfile directory":               {"scripts/run/Dockerfile", "FROM runner:2.1\n", `lists "/scripts/run", which pins runner:2.1`},
		"image beside a documented one":      {"run2/Dockerfile", "FROM ghcr.io/own/base-x:2.1\n", "which pins ghcr.io/own/base-x:2.1"},
		"ARG on a documented image":          {"run2/Dockerfile", "FROM ghcr.io/own/base:2.1\nARG HELM_VERSION=v4.3.1\n", "run2/Dockerfile:2: HELM_VERSION=v4.3.1"},
		"dockerfile frontend":                {"Dockerfile", "# syntax=other/frontend:1.0\nFROM golang:1.27\n", "the frontend other/frontend:1.0 has no updatecli target"},
		"manifest directory":                 {"deploy/new/pod.yaml", "apiVersion: v1\nkind: Pod\nspec:\n  containers:\n  - image: redis:8.0\n", `lists "/deploy/new", which pins redis:8.0`},
		"manifest in a later document":       {"deploy/new/pod.yaml", "apiVersion: v1\nkind: Namespace\n---\napiVersion: v1\nkind: Pod\nimage: redis:8.0\n", `lists "/deploy/new"`},
		"file Dependabot skips":              {"deploy/app/patch.yaml", "spec:\n  image: redis:8.0\n", "Dependabot skips this file"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			tree := covered()
			tree[tc.file] = tc.body
			res, err := run(t, tree)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(res.findings, func(f string) bool { return strings.Contains(f, tc.want) }) {
				t.Errorf("no finding contains %q; got:\n%s", tc.want, strings.Join(res.findings, "\n"))
			}
		})
	}
}

func TestUnusableInputIsAnError(t *testing.T) {
	tests := map[string]func(map[string]string){
		"manual section renamed":  func(m map[string]string) { m[docPath] = "## Manual pins\n" },
		"no manifests":            func(m map[string]string) { delete(m, "updatecli.d/tool.yaml") },
		"target of another kind":  func(m map[string]string) { m["updatecli.d/tool.yaml"] = "targets:\n  x: {kind: yaml}\n" },
		"empty dependabot config": func(m map[string]string) { m[dependabotPath] = "version: 2\n" },
		"unparseable manifest":    func(m map[string]string) { m["deploy/app/deployment.yaml"] = "a: b: c\n" },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			tree := covered()
			mutate(tree)
			if res, err := run(t, tree); err == nil {
				t.Errorf("want an error, got %d finding(s)", len(res.findings))
			}
		})
	}
}
