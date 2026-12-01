"""MkDocs hook that keeps hand-written page links working in the offline export.

When directory URLs are off (`make docs-export`), each relative directory link in raw
HTML that names a published page is rewritten to that page's `.html` file:

    ../operations/foo/#bar  ->  operations/foo.html#bar   (from why-gag.html)

A directory link naming no page is left for the export's own link check to report.
See docs/development/website.md § Offline export.
"""

from __future__ import annotations

import posixpath
import re

# A relative href ending in `/`, with an optional fragment. Schemes, root-absolute
# paths, and bare fragments are excluded by the lookahead.
_DIR_HREF = re.compile(r'href="(?![A-Za-z][A-Za-z0-9+.-]*:|/|#)([^"#?]*/)(#[^"]*)?"')


def directory_url(src_uri: str) -> str:
    """The URL MkDocs gives a page when directory URLs are on, e.g. `operations/foo/`."""
    stem = src_uri[:-3] if src_uri.endswith(".md") else src_uri
    if posixpath.basename(stem) in ("index", "README"):
        stem = posixpath.dirname(stem)
    return f"{stem}/" if stem else ""


def rewrite(html: str, page_src: str, page_url: str, pages: dict[str, str]) -> str:
    """Rewrite directory links in `html`, a page whose source is `page_src` and
    whose output is `page_url`. `pages` maps each page's directory URL to its
    output URL."""
    here = directory_url(page_src)
    origin = posixpath.dirname(page_url) or "."

    def sub(m: re.Match[str]) -> str:
        target = posixpath.normpath(posixpath.join(here, m.group(1)))
        key = "" if target == "." else f"{target}/"
        if key not in pages:
            return m.group(0)
        return f'href="{posixpath.relpath(pages[key], origin)}{m.group(2) or ""}"'

    return _DIR_HREF.sub(sub, html)


def on_page_content(html, page, config, files, **kwargs):
    if config["use_directory_urls"]:
        return html
    pages = {directory_url(f.src_uri): f.url for f in files.documentation_pages()}
    return rewrite(html, page.file.src_uri, page.file.url, pages)
