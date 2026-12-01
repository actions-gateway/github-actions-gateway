#!/usr/bin/env bash
#
# claude-no-subagent-workers-hook.sh — Claude Code PreToolUse hook that asks
# before an Agent/Task spawn that looks like a parallel-dispatch worker, which
# must be a task chip. Why, and why it asks and does not deny:
# docs/development/parallel-dispatch.md § The sub-agent rule is enforced here.
#
# Decision (fail-open: a parse or tool error, or a missing jq, allows):
#   * not Agent/Task, or a read-only subagent_type (Explore, Plan,
#     claude-code-guide, statusline-setup)             -> allow unchanged
#   * isolation == "worktree", or a prompt carrying PR-producing verbs
#     (gh pr create, git push/commit, "open a PR", self-heal,
#     implement Q<NN>)                                  -> ask
#   * anything else                                     -> allow unchanged
#
# Wired up by .claude/settings.json as a PreToolUse hook on the Task|Agent
# matcher.
set -euo pipefail
# Fail open on bash 3.2 (stock macOS), where inherit_errexit does not exist:
# a hook must never block a tool call, which outranks the errexit coverage.
shopt -s inherit_errexit 2>/dev/null || true

# emit_allow_unchanged exits 0 with no output, letting the spawn proceed through
# Claude Code's normal permission flow untouched.
emit_allow_unchanged() {
	exit 0
}

# is_readonly_agent_type returns success for subagent types that only read —
# they never produce a PR and so are never the misuse this hook guards against.
is_readonly_agent_type() {
	local agent_type="$1"
	case "$agent_type" in
	Explore | Plan | claude-code-guide | statusline-setup) return 0 ;;
	*) return 1 ;;
	esac
}

# looks_like_worker returns success when the prompt carries verbs that mean the
# sub-agent is meant to produce and tend a PR — i.e. it is really a dispatch
# worker that belongs in its own session. Matching is case-insensitive.
looks_like_worker() {
	local prompt
	prompt="$(printf '%s' "$1" | tr '[:upper:]' '[:lower:]')"
	[[ "$prompt" =~ gh\ pr\ create ]] && return 0
	[[ "$prompt" =~ git\ (push|commit) ]] && return 0
	[[ "$prompt" =~ open\ a\ (pull\ request|pr) ]] && return 0
	[[ "$prompt" =~ self-heal ]] && return 0
	[[ "$prompt" =~ implement\ q[0-9]+ ]] && return 0
	return 1
}

main() {
	# jq is required to parse the hook payload safely.
	command -v jq >/dev/null 2>&1 || emit_allow_unchanged

	local input
	input="$(cat)"
	[[ -n "$input" ]] || emit_allow_unchanged

	local tool_name agent_type isolation prompt
	tool_name="$(printf '%s' "$input" | jq -r '.tool_name // empty' 2>/dev/null || true)"
	case "$tool_name" in
	Agent | Task) ;;
	*) emit_allow_unchanged ;;
	esac

	agent_type="$(printf '%s' "$input" | jq -r '.tool_input.subagent_type // empty' 2>/dev/null || true)"
	isolation="$(printf '%s' "$input" | jq -r '.tool_input.isolation // empty' 2>/dev/null || true)"
	prompt="$(printf '%s' "$input" | jq -r '.tool_input.prompt // empty' 2>/dev/null || true)"

	# Known read-only agent types are always fine.
	if is_readonly_agent_type "$agent_type"; then
		emit_allow_unchanged
	fi

	# Fire only on the misuse shape: an own-worktree mutation agent, or a prompt
	# that reads like a PR-producing worker.
	if [[ "$isolation" == "worktree" ]] || looks_like_worker "$prompt"; then
		jq -cn '{
			hookSpecificOutput: {
				hookEventName: "PreToolUse",
				permissionDecision: "ask",
				permissionDecisionReason: "This looks like a parallel-dispatch worker (own worktree or PR-producing prompt). Workers must be full Claude Code sessions — spawn a task chip (mcp__ccd_session__spawn_task), not an Agent/Task sub-agent: a sub-agent has no branch of its own, cannot self-heal its PR, and dies with the dispatcher turn. See docs/development/parallel-dispatch.md. Continue only if this is a one-off research/build agent."
			}
		}'
		exit 0
	fi

	emit_allow_unchanged
}

main "$@"
