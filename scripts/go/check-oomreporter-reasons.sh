#!/usr/bin/env bash
#
# Fail when the reasons cmd/oomreporter writes and the ones the AGC reads differ.
# The AGC handles a reason it has no words for as no answer, so a reason added or
# renamed on one side alone turns UseReportedLimit into AssumeContainerLimit for
# that kill with no error anywhere. The two modules import nothing of each other
# (check-oomreporter-imports.sh), so the sets are compared here, as text.
#
# Two pairs: the reasons the reporter writes against the keys of the AGC's
# oomReasonWords, and the reporter's counter limits (a constant ending in Limit,
# without the Log prefix) against the AGC's oomLimitReasons. The reporter writes
# each Reason constant, and Log<limit> for each limit, which Reason.Log derives
# whether or not a constant spells it. Refuses with rc 2 where either side reads
# fewer than two reasons, or rule.go declares a name in a form it does not read.
# Usage: scripts/go/check-oomreporter-reasons.sh
set -euo pipefail
shopt -s inherit_errexit

REPO_ROOT="$(git rev-parse --show-toplevel)"
cd "$REPO_ROOT"

RULE=cmd/oomreporter/internal/rule/rule.go
PROV=cmd/agc/internal/provisioner

# reporter_reasons — the value of each `X Reason = "V"` constant, one per line,
# and `? LINE` for an exported name given a value in any other form.
reporter_reasons() {
	awk 'match($0, /^[[:space:]]*[A-Z][A-Za-z0-9_]*[[:space:]]+Reason[[:space:]]*=[[:space:]]*"[^"]+"/) {
		s = substr($0, RSTART, RLENGTH); sub(/^[^"]*"/, "", s); sub(/"$/, "", s); print s; next
	}
	/^[[:space:]]*[A-Z][A-Za-z0-9_]*([[:space:]]+[A-Za-z0-9_.]+)?[[:space:]]*=[^=]/ { print "? " $0 }' "$RULE" | sort -u
}

# agc_consts — `name value` for each string constant of the provisioner package.
agc_consts() {
	awk 'match($0, /^const[[:space:]]+[A-Za-z_][A-Za-z0-9_]*[[:space:]]*=[[:space:]]*"[^"]*"/) {
		s = substr($0, RSTART, RLENGTH); split(s, f, /[[:space:]=]+/)
		v = s; sub(/^[^"]*"/, "", v); sub(/"$/, "", v); print f[2], v
	}' "$PROV"/*.go
}

# agc_keys VAR — the keys of the map literal `var VAR = map[string]...{ ... }`, a
# constant's name resolved to its value.
agc_keys() {
	local var="$1"
	awk -v var="$var" '
		FNR == NR { c[$1] = $2; next }
		$0 ~ "^var " var " = map\\[string\\]" { inside = 1; next }
		inside && /^}/ { inside = 0 }
		!inside { next }
		{
			line = $0
			while (match(line, /^[[:space:]]*("[A-Za-z0-9_]+"|[A-Za-z_][A-Za-z0-9_]*)[[:space:]]*:/)) {
				k = substr(line, RSTART, RLENGTH); sub(/^[[:space:]]*/, "", k); sub(/[[:space:]]*:$/, "", k)
				if (k ~ /^"/) { gsub(/"/, "", k); print k } else if (k in c) print c[k]; else print "?" k
				line = substr(line, RSTART + RLENGTH)
				if (!sub(/^[[:space:]]*true[[:space:]]*,/, "", line)) break
			}
		}' <(agc_consts) "$PROV"/*.go | sort -u
}

# compare NAME REPORTER AGC — rc 1 with the difference where the sets differ.
compare() {
	local name="$1" reporter="$2" agc="$3" only
	if (($(wc -l <<<"$reporter") < 2 || $(wc -l <<<"$agc") < 2)); then
		printf 'check-oomreporter-reasons: read fewer than two %s on one side, so this checks nothing\n' "$name" >&2
		return 2
	fi
	if [[ "$reporter" == "$agc" ]]; then
		return 0
	fi
	only="$(comm -23 <(printf '%s\n' "$reporter") <(printf '%s\n' "$agc"))"
	[[ -z "$only" ]] || printf '%s the reporter writes and the AGC does not know:\n%s\n' "$name" "$only" >&2
	only="$(comm -13 <(printf '%s\n' "$reporter") <(printf '%s\n' "$agc"))"
	[[ -z "$only" ]] || printf '%s the AGC knows and the reporter does not write:\n%s\n' "$name" "$only" >&2
	return 1
}

declared="$(reporter_reasons)"
unread="$(grep '^? ' <<<"$declared" || true)"
if [[ -n "$unread" ]]; then
	printf 'check-oomreporter-reasons: %s declares a name in a form this does not read:\n%s\n' "$RULE" "${unread//\? /}" >&2
	exit 2
fi
limits="$(grep -E '^[A-Za-z]+Limit$' <<<"$declared" | grep -v '^Log' || true)"
reasons="$({ printf '%s\n' "$declared"; awk '{ print "Log" $0 }' <<<"$limits"; } | sort -u)"

rc=0
compare "reasons ($RULE, oomReasonWords in $PROV)" "$reasons" "$(agc_keys oomReasonWords)" || rc=$?
r=0
compare "limits ($RULE, oomLimitReasons in $PROV)" "$limits" "$(agc_keys oomLimitReasons)" || r=$?
((r > rc)) && rc=$r
((rc == 0)) && echo "check-oomreporter-reasons: ok ($(wc -l <<<"$reasons" | tr -d ' ') reasons, $(wc -l <<<"$limits" | tr -d ' ') limits)"
exit "$rc"
