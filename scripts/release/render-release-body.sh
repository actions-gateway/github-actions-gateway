#!/usr/bin/env bash
# render-release-body.sh — turn a release note into the body GitHub should publish.
#
#   scripts/release/render-release-body.sh docs/releases/vX.Y.Z.md > tmp/body.md
#
# Writes to stdout; exit 2 on a usage or read error. Paragraphs, list-item
# continuations and blockquote bodies are joined onto one line. Structure is
# never touched: fences, tables, headings, HTML and the bullets themselves
# survive byte for byte, and a `> [!WARNING]` marker stays on its own line.
# Why, and how to verify a rendered body against GitHub's own renderer:
# docs/operations/release.md § The section skeleton, "Do not hard-wrap".
set -euo pipefail
shopt -s inherit_errexit

usage() {
	cat >&2 <<-EOF
		usage: $(basename "$0") <release-note.md>

		  Joins prose paragraphs onto one line, leaving lists, tables, headings,
		  quotes, fenced code and HTML blocks untouched. Writes to stdout.
	EOF
	exit 2
}

[[ $# -eq 1 ]] || usage
[[ "$1" == -h || "$1" == --help ]] && usage
[[ -f "$1" ]] || {
	echo "render-release-body: not a file: $1" >&2
	exit 2
}

# The join is a single awk pass so the file is never rewritten in place: this is a
# renderer, and the source of truth stays the file in docs/releases/.
#
# A "block" is a run of non-blank lines. Its FIRST line decides the whole block,
# which is what keeps a list item's continuation lines with their item rather than
# folding them into the preceding paragraph.
awk '
	# pending holds the line being assembled; mode says what may join it.
	function flush() {
		if (pending != "") print pending
		pending = ""
		mode = ""
	}
	function emit(s) { flush(); print s }
	function strip(s) { sub(/^[ \t]+/, "", s); return s }

	# A fenced block runs to its closing fence and is never reflowed, blank lines
	# inside it included — those blanks are content, not block separators.
	/^[ \t]*(```|~~~)/ { flush(); infence = !infence; print; next }
	infence { print; next }

	/^[ \t]*$/ { flush(); print; next }

	# Structure, always verbatim: headings, tables, HTML, thematic breaks, link
	# reference definitions.
	/^[ \t]*(#|\||<|\[[^]]*\]:)/ { emit($0); next }
	/^[ \t]*([-*_][ \t]*){3,}$/  { emit($0); next }

	# Blockquotes. An alert marker must stay alone on its line; the rest of the
	# quote is one paragraph and joins, keeping the "> " prefix.
	/^[ \t]*>/ {
		body = $0
		sub(/^[ \t]*>[ \t]?/, "", body)
		if (body ~ /^\[!/) { emit($0); mode = "quote"; next }
		if (mode == "quote" && pending != "") { pending = pending " " body; next }
		flush()
		pending = "> " body
		mode = "quote"
		next
	}

	# A list bullet opens a new item. Its own text starts the line; indented
	# continuations below fold into it.
	/^[ \t]*([-*+][ \t]|[0-9]+[.)][ \t])/ { flush(); pending = $0; mode = "list"; next }

	# Indented and not continuing a list: a code block, left alone.
	/^(    |\t)/ { if (mode != "list") { emit($0); next } }

	{
		if (mode == "list" || mode == "prose") pending = pending " " strip($0)
		else { flush(); pending = $0; mode = "prose" }
		next
	}

	END { flush() }
' "$1"
