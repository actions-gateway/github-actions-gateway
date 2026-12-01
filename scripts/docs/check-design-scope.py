#!/usr/bin/env python3
"""Fail a branch that states an operator-visible scope in docs/design/ and nowhere else.

The trigger is a scope phrase the branch ADDED under docs/design/, in one of two
categories: an admission rejection or a changed default. A line carrying
`operator-surface: <reason>` is silenced, and only that line. With no merge-base (a
shallow clone) the gate skips, because a gate that reddened every PR whenever its inputs
were missing would be switched off; `DESIGN_SCOPE_REQUIRE_BASE=1` turns that skip into a
hard error for a caller that arranged a base. Why the
trigger, the vocabulary and the escape are these, and what adding a category takes:
docs/development/testing.md § "The design-doc scope gate".

Usage:
    check-design-scope.py [--base REV]

Exit status: 0 clean, 1 when the branch adds a scope statement and touches no operator
doc, 2 when a base was required and could not be resolved.
"""

from __future__ import annotations

import argparse
import os
import re
import subprocess
import sys

DESIGN_DIR = "docs/design/"
OPERATOR_DIR = "docs/operations/"

# Calibrated over docs/design/ (measured 2026-09-12); see the module docstring for
# the counts and for why three further categories were cut.
SCOPE_PATTERNS = {
    "admission-reject": re.compile(
        r"\b(is rejected|are rejected|rejects the|admission (?:rejects|rejection)"
        r"|denied by admission)\b",
        re.I,
    ),
    "default-change": re.compile(r"\b(defaults? to|the default is|by default,)\b", re.I),
}
EXEMPT_RE = re.compile(r"operator-surface:\s*\S")


def git(*args: str) -> tuple[int, str]:
    p = subprocess.run(["git", *args], capture_output=True, text=True, check=False)
    return p.returncode, p.stdout


def resolve_base(explicit: str | None) -> str | None:
    if explicit:
        return explicit
    rc, out = git("merge-base", "HEAD", "origin/main")
    return out.strip() if rc == 0 and out.strip() else None


def added_lines(base: str, path: str) -> list[tuple[int, str]]:
    """Return (line number in the new file, text) for every line this branch added."""
    rc, out = git("diff", "--unified=0", base, "--", path)
    if rc != 0:
        return []
    added: list[tuple[int, str]] = []
    lineno = 0
    for line in out.splitlines():
        m = re.match(r"^@@ -\d+(?:,\d+)? \+(\d+)(?:,\d+)? @@", line)
        if m:
            lineno = int(m.group(1))
            continue
        if line.startswith("+++") or line.startswith("---"):
            continue
        if line.startswith("+"):
            added.append((lineno, line[1:]))
            lineno += 1
        elif not line.startswith("-"):
            lineno += 1
    return added


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--base", help="revision to diff against, in place of the merge-base")
    args = ap.parse_args()

    rc, root = git("rev-parse", "--show-toplevel")
    if rc == 0 and root.strip():
        os.chdir(root.strip())

    base = resolve_base(args.base)
    if base is None:
        msg = "check-design-scope: no merge-base with origin/main resolved"
        if os.environ.get("DESIGN_SCOPE_REQUIRE_BASE") == "1":
            print(f"{msg}, and a base was required", file=sys.stderr)
            return 2
        print(f"{msg}; skipping (shallow clone?)", file=sys.stderr)
        return 0

    rc, out = git("diff", "--name-only", base)
    changed = [f for f in out.splitlines() if f]
    design = [f for f in changed if f.startswith(DESIGN_DIR)]
    touched_operator = any(f.startswith(OPERATOR_DIR) for f in changed)

    findings: list[tuple[str, int, str, str]] = []
    for path in design:
        for lineno, text in added_lines(base, path):
            if EXEMPT_RE.search(text):
                continue
            for kind, pat in SCOPE_PATTERNS.items():
                if pat.search(text):
                    findings.append((path, lineno, kind, text.strip()))
                    break

    if not findings:
        print(
            f"check-design-scope: ok ({len(design)} design file(s) changed, "
            f"no operator-visible scope statement added)"
        )
        return 0

    if touched_operator:
        print(
            f"check-design-scope: ok ({len(findings)} scope statement(s) added under "
            f"{DESIGN_DIR}, and this branch updates {OPERATOR_DIR} too)"
        )
        return 0

    print(
        f"check-design-scope: this branch adds {len(findings)} operator-visible scope "
        f"statement(s) under {DESIGN_DIR} and changes nothing under {OPERATOR_DIR}.",
        file=sys.stderr,
    )
    print(
        "A design-doc-only update is the classic miss: the operator who hits the "
        "rejection never reads docs/design/. See "
        "docs/development/doc-update-matrix.md. Write the operator half — a "
        "troubleshooting runbook keyed on the exact message, and the usage doc for "
        "the action that changed — or, where an operations page already says this, "
        "mark the line `operator-surface: <reason>`.",
        file=sys.stderr,
    )
    for path, lineno, kind, text in findings:
        print(f"  {path}:{lineno}: [{kind}] {text[:120]}", file=sys.stderr)
    return 1


if __name__ == "__main__":
    sys.exit(main())
