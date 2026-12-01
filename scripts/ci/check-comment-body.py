#!/usr/bin/env python3
"""Fail a change that adds a line to a Go in-body comment block over three lines.

Picks the Go files a branch changes and the lines it adds, the same way
check-comment-provenance.py does, and hands them to devtools/ci/commentcap, which
finds the blocks. Two lines is the review standard in
docs/development/code-comments.md; three is the mechanical ceiling.

Usage:
    check-comment-body.py --bin COMMENTCAP [--base REV] [--all]

--all reads every Go file in the tree and prints each block over the limit.

Exit status: 0 clean, 1 on a finding, 2 when COMMENT_BODY_REQUIRE_BASE=1 and no
merge-base with origin/main resolves, or when commentcap cannot read a file.
"""

from __future__ import annotations

import argparse
import importlib.util
import os
import re
import subprocess
import sys

_spec = importlib.util.spec_from_file_location(
    "provenance", os.path.join(os.path.dirname(__file__), "check-comment-provenance.py")
)
cp = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(cp)


def in_scope(path: str) -> bool:
    if cp.language(path) != "go" or os.path.islink(path) or not os.path.isfile(path):
        return False
    try:
        with open(path, encoding="utf-8") as fh:
            head = fh.read(2000)
    except (OSError, UnicodeDecodeError):
        return False
    return not cp.GENERATED_HEADER_RE.search(head)


def added_lines(base: str) -> dict[str, set[int]] | None:
    """Map each changed path to its added line numbers, pairing renames so a moved file adds none."""
    rc, out = cp.git("-c", "core.quotePath=false", "diff", "--unified=0", "--find-renames",
                     "--diff-filter=d", "--no-color", "--no-ext-diff",
                     "--src-prefix=a/", "--dst-prefix=b/", base)
    if rc != 0:
        return None
    added: dict[str, set[int]] = {}
    path, prev = None, ""
    for line in out.splitlines():
        header, prev = prev.startswith("--- ") and line.startswith("+++ "), line
        if header:
            path = line[6:] if line.startswith("+++ b/") else None
            if path is not None:
                added.setdefault(path, set())
            continue
        m = re.match(r"^@@ -\d+(?:,\d+)? \+(\d+)(?:,(\d+))? @@", line)
        if m and path is not None:
            start, count = int(m.group(1)), int(m.group(2) or "1")
            added[path].update(range(start, start + count))
    return added


def main() -> int:
    ap = argparse.ArgumentParser(description=(__doc__ or "").split("\n")[0])
    ap.add_argument("--bin", required=True, help="the built commentcap binary")
    ap.add_argument("--base", help="revision to diff against, in place of the merge-base")
    ap.add_argument("--all", action="store_true", help="read every Go file in the tree")
    args = ap.parse_args()

    rc, root = cp.git("rev-parse", "--show-toplevel")
    if rc == 0 and root.strip():
        os.chdir(root.strip())

    spec: list[str] = []
    if args.all:
        _, out = cp.git("-c", "core.quotePath=false", "ls-files")
        spec = [f"{p}\t*" for p in sorted(out.splitlines()) if p and in_scope(p)]
    else:
        base = cp.resolve_base(args.base)
        if base is None:
            msg = "check-comment-body: no merge-base with origin/main resolved"
            if os.environ.get("COMMENT_BODY_REQUIRE_BASE") == "1":
                print(f"{msg}, and a base was required", file=sys.stderr)
                return 2
            print(f"{msg}; skipping (shallow clone?)", file=sys.stderr)
            return 0
        rc, sha = cp.git("rev-parse", "--verify", "--quiet", f"{base}^{{commit}}")
        base = sha.strip() if rc == 0 and sha.strip() else base
        added = added_lines(base)
        if added is None:
            print(f"check-comment-body: git diff against {base} failed", file=sys.stderr)
            return 2
        _, untracked = cp.git("-c", "core.quotePath=false", "ls-files", "--others", "--exclude-standard")
        new = {f for f in untracked.splitlines() if f}
        print(f"check-comment-body: Go lines added since {base[:12]}", flush=True)
        for path in sorted(set(added) | new):
            if not in_scope(path):
                continue
            if path in new:
                spec.append(f"{path}\t*")
            elif added[path]:
                spec.append(f"{path}\t{','.join(map(str, sorted(added[path])))}")

    cmd = [args.bin] + (["-report"] if args.all else [])
    rc = subprocess.run(cmd, input="\n".join(spec) + "\n", text=True, check=False).returncode
    if rc == 1:
        print("Trim the block to what a later reader needs and move the rest to the commit "
              "or docs/; see docs/development/code-comments.md § Length.", file=sys.stderr)
    return rc


if __name__ == "__main__":
    sys.exit(main())
