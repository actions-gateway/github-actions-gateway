# A wall-clock bound on one command, for calls a retry count or the caller's own
# patience cannot end. Source, don't execute:
#
#   # shellcheck source=scripts/lib/bounded.sh
#   source "$REPO_ROOT/scripts/lib/bounded.sh"
# shellcheck shell=bash

# kill_tree PID — SIGKILL PID and every process descended from it. The docker
# CLI forwards SIGTERM to its buildx plugin and waits on it, so a TERM leaves
# both blocked on a hung credential helper; KILL cannot be caught. The tree is
# read before any kill, while the descendants still have PID as an ancestor.
kill_tree() {
	local pids
	pids="$(ps -A -o pid= -o ppid= | awk -v root="$1" '
		{ parent[$1] = $2 }
		END {
			for (p in parent) {
				q = p
				while (q != root && q in parent && q > 1) q = parent[q]
				if (q == root) print p
			}
		}')"
	# shellcheck disable=SC2086 # one PID per word
	kill -KILL $pids 2>/dev/null || true
}

# run_bounded SECONDS COMMAND [ARG...] — run COMMAND, returning its status, or
# 124 after killing its process tree once SECONDS have passed. The deadline has
# one-second granularity, rounded up. Capture output in a file rather than
# $(...), which a process that escaped the kill would hold open.
run_bounded() {
	local limit="$1" pid started=$SECONDS traps
	shift
	# <&0 keeps the caller's stdin, which bash otherwise swaps for /dev/null.
	"$@" <&0 &
	pid=$!
	# A background child ignores SIGINT, so Ctrl-C would orphan it.
	traps="$(trap -p INT TERM)"
	# shellcheck disable=SC2064 # pid and traps are fixed here
	trap "kill_tree $pid; trap - INT; ${traps:-:}; kill -INT \$BASHPID" INT
	# shellcheck disable=SC2064
	trap "kill_tree $pid; trap - TERM; ${traps:-:}; kill -TERM \$BASHPID" TERM
	local status=0
	while kill -0 "$pid" 2>/dev/null; do
		if ((SECONDS - started > limit)); then
			kill_tree "$pid"
			wait "$pid" 2>/dev/null || true
			echo "timed out after ${limit}s: $1 ${2:-}" >&2
			status=124
			break
		fi
		# command -p skips a sleep a test stubbed on PATH. The subshell matters:
		# run here, it hashes /bin/sleep and the caller's later sleep uses it.
		(command -p sleep 0.1)
	done
	trap - INT TERM
	eval "$traps"
	if ((status != 124)); then
		wait "$pid" || status=$?
	fi
	return "$status"
}

# docker_config_hint — print the shell line that sidesteps a hung Docker
# credential helper. A fresh DOCKER_CONFIG drops the helper, and the plugin link
# keeps buildx, which Docker Desktop installs only under ~/.docker/cli-plugins.
docker_config_hint() {
	# shellcheck disable=SC2016 # printed for the operator to run
	printf '%s\n' 'export DOCKER_CONFIG=$(mktemp -d); ln -s ~/.docker/cli-plugins "$DOCKER_CONFIG/cli-plugins"'
}
