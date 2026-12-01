"""MkDocs hook that derives the release the docs-site announce bar advertises.

Exposes `config.extra.release.version` to `overrides/main.html`, resolved as:

1. `$GAG_DOCS_RELEASE`, when set.
2. Otherwise the highest stable `vX.Y.Z` git tag: a SemVer core of `0.x`, or any `-`
   suffix (`-rc`/`-alpha`/`-beta`), is a prerelease.
3. Otherwise the empty string, which renders a version-free banner.

It names the newest release, not the version being built. To see what the banner
will name without building the site, run `python3 hooks/release_version.py`. See
docs/development/website.md § The announce bar.
"""

from __future__ import annotations

import os
import re
import subprocess
import sys

# A stable release tag: `vX.Y.Z` with a non-zero major and no prerelease suffix.
_STABLE_TAG = re.compile(r"^v([1-9][0-9]*)\.([0-9]+)\.([0-9]+)$")


def _from_git(repo_dir):
    """Return the highest stable `vX.Y.Z` tag in repo_dir, or "" if there is none.

    Any git failure (no repository, no git binary, a shallow clone with no tags)
    is not an error: the caller falls back to a version-free banner.
    """
    try:
        completed = subprocess.run(
            ["git", "-C", repo_dir, "tag", "--list", "v*"],
            capture_output=True,
            text=True,
            timeout=30,
            check=True,
        )
    except (OSError, subprocess.SubprocessError):
        return ""

    best_key = None
    best_tag = ""
    for tag in completed.stdout.split():
        match = _STABLE_TAG.match(tag)
        if match is None:
            continue
        # Compare numerically, not lexically: `v1.10.0` sorts below `v1.9.0` as
        # a string.
        key = tuple(int(part) for part in match.groups())
        if best_key is None or key > best_key:
            best_key, best_tag = key, tag
    return best_tag


def resolve(repo_dir):
    """Return the release the announce bar should name, or "" if there is none."""
    return os.environ.get("GAG_DOCS_RELEASE", "").strip() or _from_git(repo_dir)


def on_config(config):
    """Populate `config.extra.release.version` before any page is rendered."""
    repo_dir = os.path.dirname(os.path.abspath(config["config_file_path"]))
    config["extra"].setdefault("release", {})["version"] = resolve(repo_dir)
    return config


if __name__ == "__main__":
    print(resolve(sys.argv[1] if len(sys.argv) > 1 else os.getcwd()))
