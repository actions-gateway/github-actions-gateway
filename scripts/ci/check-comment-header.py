#!/usr/bin/env python3
"""Fail a change that adds a shell or Python script whose header runs over 30 lines.

The header is every comment line above the script's first line of code: `#` lines
and, in Python, the module docstring, with the shebang and `# shellcheck` or coding
directives left out. Only added files are read, so an edit to an existing script
passes, as does a rename and a file listed in scripts/ci/vendored-skills.tsv.
Ten lines is the review standard in docs/development/code-comments.md; 30 is the
mechanical ceiling.

Usage:
    check-comment-header.py [--base REV] [--all]

--all reads every script in the tree and prints each header over the limit.

Exit status: 0 clean, 1 on a finding, 2 when COMMENT_HEADER_REQUIRE_BASE=1 and no
merge-base with origin/main resolves.
"""

from __future__ import annotations

import argparse
import ast
import importlib.util
import os
import re
import sys

LIMIT = 30
VENDORED_TSV = "scripts/ci/vendored-skills.tsv"
DIRECTIVE_RE = re.compile(r"^#\s*(shellcheck\s|-\*-|vim?:)")

_spec = importlib.util.spec_from_file_location(
    "provenance", os.path.join(os.path.dirname(__file__), "check-comment-provenance.py")
)
cp = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(cp)


def module_docstring_lines(src: str) -> set[int]:
    try:
        body = ast.parse(src).body
    except SyntaxError:
        return set()
    if body and isinstance(body[0], ast.Expr) and isinstance(body[0].value, ast.Constant) \
            and isinstance(body[0].value.value, str):
        return set(range(body[0].lineno, (body[0].end_lineno or body[0].lineno) + 1))
    return set()


def header_length(lang: str, src: str) -> int:
    comments = {n for n, _ in cp.LEXERS[lang](src)}
    doc = module_docstring_lines(src) if lang == "python" else set()
    count = 0
    for n, text in enumerate(src.split("\n"), 1):
        s = text.strip()
        if n in doc:
            count += 1
            continue
        if not s or (n == 1 and s.startswith("#!")):
            continue
        if not (s.startswith("#") and n in comments):
            break
        if not DIRECTIVE_RE.match(s):
            count += 1
    return count


def vendored_paths() -> set[str]:
    try:
        with open(VENDORED_TSV, encoding="utf-8") as fh:
            rows = [ln.split("\t")[0] for ln in fh if ln.strip() and not ln.startswith("#")]
    except OSError:
        return set()
    return {r.strip() for r in rows}


def added_files(base: str) -> list[str] | None:
    rc, out = cp.git("-c", "core.quotePath=false", "diff", "--name-only",
                     "--find-renames", "--diff-filter=A", base)
    if rc != 0:
        return None
    _, untracked = cp.git("-c", "core.quotePath=false", "ls-files", "--others", "--exclude-standard")
    return sorted({f for f in (out + untracked).splitlines() if f})


def main() -> int:
    ap = argparse.ArgumentParser(description=(__doc__ or "").split("\n")[0])
    ap.add_argument("--base", help="revision to diff against, in place of the merge-base")
    ap.add_argument("--all", action="store_true", help="read every script in the tree")
    args = ap.parse_args()

    rc, root = cp.git("rev-parse", "--show-toplevel")
    if rc == 0 and root.strip():
        os.chdir(root.strip())

    if args.all:
        _, out = cp.git("-c", "core.quotePath=false", "ls-files")
        paths = sorted(f for f in out.splitlines() if f)
        where = "the tree"
    else:
        base = cp.resolve_base(args.base)
        if base is None:
            msg = "check-comment-header: no merge-base with origin/main resolved"
            if os.environ.get("COMMENT_HEADER_REQUIRE_BASE") == "1":
                print(f"{msg}, and a base was required", file=sys.stderr)
                return 2
            print(f"{msg}; skipping (shallow clone?)", file=sys.stderr)
            return 0
        rc, sha = cp.git("rev-parse", "--verify", "--quiet", f"{base}^{{commit}}")
        base = sha.strip() if rc == 0 and sha.strip() else base
        paths = added_files(base)
        if paths is None:
            print(f"check-comment-header: git diff against {base} failed", file=sys.stderr)
            return 2
        where = f"files added since {base[:12]}"

    vendored = vendored_paths()
    findings, read = [], 0
    for path in paths:
        lang = cp.language(path)
        if lang not in ("shell", "python") or path in vendored:
            continue
        try:
            with open(path, encoding="utf-8") as fh:
                src = fh.read()
        except (OSError, UnicodeDecodeError):
            continue
        if cp.GENERATED_HEADER_RE.search(src[:2000]):
            continue
        read += 1
        n = header_length(lang, src)
        if n > LIMIT:
            findings.append((path, n))

    for path, n in findings:
        print(f"{path}: header is {n} comment lines, over the {LIMIT}-line ceiling")
    print(f"check-comment-header: {read} script(s) read among {where}, {len(findings)} over {LIMIT} lines")
    if findings and not args.all:
        print("Move usage into a usage() heredoc and rationale into docs/; "
              "see docs/development/code-comments.md § Length.", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
