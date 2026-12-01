#!/usr/bin/env bash
#
# verify-pages-artifact.sh — fail when the assembled Pages artifact does not
# contain the version the run is deploying.
#
# A stale archive still has a root index.html and a CNAME, so this asserts the
# version itself. It reads the assembled directory, not the site; the published
# half is verify-pages-live.sh, which runs after the deploy. Why two checks:
# docs/development/website.md § What the publish job verifies, and why it takes
# two checks.
#
# Usage:
#   verify-pages-artifact.sh --site DIR --version V [--alias A]
#
#   --site DIR   Assembled artifact root (the workflow's _site).
#   --version V  Version id this run deployed (e.g. 1.6.0, or dev).
#   --alias A    Alias this run claimed (e.g. stable). Blank = none claimed,
#                which is a backport that is not the highest release, and every
#                `dev` deploy.
#   --stable-tag This run is a stable release tag push. Resolved from the git
#                ref alone, so it shares no derivation with the alias above.
#
# Assertions: verify-pages-artifact-test.sh, under `make scripts-test`.
set -euo pipefail
shopt -s inherit_errexit

SITE=""
VERSION=""
ALIAS=""
stable_tag=0

while (($# > 0)); do
	case "$1" in
	--site)
		SITE="${2:-}"
		shift
		;;
	--version)
		VERSION="${2:-}"
		shift
		;;
	--alias)
		ALIAS="${2:-}"
		shift
		;;
	--stable-tag)
		stable_tag=1
		;;
	*)
		printf 'verify-pages-artifact: unknown argument: %s\n' "$1" >&2
		exit 2
		;;
	esac
	shift
done

if [[ -z "$SITE" || -z "$VERSION" ]]; then
	echo "usage: $0 --site DIR --version V [--alias A]" >&2
	exit 2
fi

SITE="${SITE%/}"
rc=0

# err MESSAGE — report a failed assertion as a workflow annotation. `::error::`
# is inert outside Actions, where the same line still reads as the failure.
err() {
	printf '::error::verify-pages-artifact: %s\n' "$1" >&2
	rc=1
}

# The root of a mike tree is the redirect stub `mike set-default` writes, not a
# built page: until some version claims the default the apex domain 404s while
# this workflow still reports success on every push. That is what happened
# between the cutover to mike and the first seed.
if [[ ! -f "$SITE/index.html" ]]; then
	err "artifact has no root index.html, so the apex domain will 404. No version owns the default; run 'mike set-default' via a workflow_dispatch seed (docs/development/website.md, Seeding already-released versions)."
fi

if [[ ! -f "$SITE/CNAME" ]]; then
	err "artifact has no root CNAME; deploying would clear the custom domain."
fi

# The version tree itself. A stale archive has every version EXCEPT the one this
# run just built, which is the only shape the two assertions above cannot see.
if [[ ! -f "$SITE/$VERSION/index.html" ]]; then
	err "artifact has no $VERSION/index.html, so this run would deploy a tree without the version it just built. The archive did not pick up the mike commit; re-run the publish job."
fi

versions="$SITE/versions.json"
if [[ ! -f "$versions" ]]; then
	err "artifact has no versions.json, so the version selector would serve nothing."
elif ! jq -e . "$versions" > /dev/null 2>&1; then
	err "artifact versions.json is not valid JSON."
else
	# `jq -e` exits 1 on a false/null result, which is the "not listed" answer
	# rather than an error; anything else is jq failing and must not read as a
	# clean pass.
	if ! jq -e --arg v "$VERSION" 'any(.[]; .version == $v)' "$versions" > /dev/null; then
		err "artifact versions.json does not list $VERSION, so the version selector would not offer it. Listed: $(jq -r 'map(.version) | join(", ")' "$versions")"
	elif [[ -n "$ALIAS" ]]; then
		if ! jq -e --arg v "$VERSION" --arg a "$ALIAS" \
			'any(.[]; .version == $v and ((.aliases // []) | index($a) != null))' "$versions" > /dev/null; then
			err "artifact versions.json does not put the '$ALIAS' alias on $VERSION, so /$ALIAS/ would keep serving the previous release. Alias currently on: $(jq -r --arg a "$ALIAS" '[.[] | select((.aliases // []) | index($a) != null) | .version] | join(", ") | if . == "" then "<no version>" else . end' "$versions")"
		fi
		# An alias with no page behind it is a 404 on every deep link. `-f`
		# resolves a symlinked alias rather than rejecting it, which is correct
		# here: actions/upload-pages-artifact tars with `--dereference
		# --hard-dereference` (measured at the pinned fc324d35, v5.0.0), so a
		# symlink is materialised into the artifact rather than shipped as one.
		# It is not a hole: `-f` is false on a DANGLING symlink, so an alias
		# pointing at a version that is not in the tree still fails here.
		if [[ ! -f "$SITE/$ALIAS/index.html" ]]; then
			err "artifact has no $ALIAS/index.html, so /$ALIAS/ would 404."
		fi
	fi
fi

# The alias the step claimed comes from the same `mike list` comparison this
# check audits, and an empty claim switches the assertion above off. So on a
# stable tag the rule is derived again here, from the ref and the artifact's
# own versions.json (docs/development/website.md § What the publish job
# verifies, and why it takes two checks).
if ((stable_tag)) && [[ -f "$versions" ]] && jq -e . "$versions" > /dev/null 2>&1; then
	highest="$(jq -r '.[].version' "$versions" |
		grep -E '^[0-9]+\.[0-9]+\.[0-9]+$' | sort -V | tail -1 || true)"
	if [[ -n "$highest" && "$highest" == "$VERSION" ]]; then
		if ! jq -e --arg v "$VERSION" \
			'any(.[]; .version == $v and ((.aliases // []) | index("stable") != null))' \
			"$versions" > /dev/null; then
			err "$VERSION is the highest release in this artifact but does not carry the 'stable' alias, so /stable/ would keep serving the previous release. The mike step reported claiming '${ALIAS:-<none>}'; check its 'mike list' step 3 output for a swallowed failure."
		fi
		# The claim-driven branch checks the alias directory too, but only when a
		# claim arrived — so in the degraded path this block exists for, nothing
		# had looked at it. Guarded on the claim rather than on rc so the two
		# cannot both report the same missing directory.
		if [[ "$ALIAS" != "stable" && ! -f "$SITE/stable/index.html" ]]; then
			err "$VERSION is the highest release in this artifact but there is no stable/index.html, so /stable/ would 404."
		fi
	fi
fi

if ((rc == 0)); then
	printf 'verify-pages-artifact: %s carries %s%s, root and CNAME present\n' \
		"$SITE" "$VERSION" "${ALIAS:+ (alias $ALIAS)}"
fi
exit "$rc"
