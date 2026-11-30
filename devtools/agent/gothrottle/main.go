// Command gothrottle decides whether a Claude Code PreToolUse Bash payload
// carries a raw `go build`/`go test` that would run outside `make`, and rewrites
// it to prepend the platform throttle prefix.
//
// Usage:
//
//	gothrottle <local-throttle.sh>   # PreToolUse payload on stdin, decision on stdout
//
// The three outcomes:
//
//   - A bare `go build`/`go test` is rewritten and allowed. Bare means literal
//     words, flags from safeFlags, and only setting-like leading assignments.
//   - A compound, redirected or wrapped form carrying `-race` is rewritten and
//     asked, never allowed, so its other segments still reach the guard hooks.
//   - A `-race` the throttle cannot be applied to is denied with the reason: more
//     than one invocation to throttle, or a probe that could not resolve the
//     prefix. An empty prefix from a probe that ran is a verdict, and passes.
//
// Anything else is silence, which Claude Code reads as no opinion, and so is
// every failure: a hook that runs on every Bash call must never be the reason
// one fails. Ten silent paths in this program and five in the entry-point
// script all produce exit 0 with empty stdout. This is the one place that
// counts them, and GOTHROTTLE_DEBUG makes each name itself on stderr, leaving
// stdout untouched.
//
// Why each outcome is what it is, and why this is a parser:
// docs/development/testing.md § Resource auto-throttle on GUI dev machines.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

type payload struct {
	ToolName  string `json:"tool_name"`
	ToolInput struct {
		Command string `json:"command"`
	} `json:"tool_input"`
}

type updatedInput struct {
	Command string `json:"command"`
}

type hookOutput struct {
	HookSpecificOutput struct {
		HookEventName            string        `json:"hookEventName"`
		PermissionDecision       string        `json:"permissionDecision"`
		PermissionDecisionReason string        `json:"permissionDecisionReason"`
		UpdatedInput             *updatedInput `json:"updatedInput,omitempty"`
	} `json:"hookSpecificOutput"`
}

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: gothrottle <local-throttle.sh>")
		os.Exit(2)
	}
	os.Exit(run(os.Args[1], os.Stdin, os.Stdout))
}

// traceEnv turns on the silent-path trace; traceOut is where it goes, a
// variable so a test can read it back.
const traceEnv = "GOTHROTTLE_DEBUG"

var traceOut io.Writer = os.Stderr

// trace names a silent path on stderr, and does nothing unless traceEnv is set.
func trace(format string, args ...any) {
	if os.Getenv(traceEnv) == "" {
		return
	}
	_, _ = fmt.Fprintf(traceOut, "gothrottle: "+format+"\n", args...)
}

func run(throttlePath string, stdin io.Reader, stdout io.Writer) int {
	raw, err := io.ReadAll(stdin)
	if err != nil {
		trace("silent: reading stdin: %v", err)
		return 0
	}
	var p payload
	if err := json.Unmarshal(raw, &p); err != nil {
		trace("silent: parsing a %d-byte payload: %v", len(raw), err)
		return 0
	}
	if p.ToolName != "Bash" || p.ToolInput.Command == "" {
		trace("silent: tool_name=%q, command is %d bytes", p.ToolName, len(p.ToolInput.Command))
		return 0
	}

	d := Decide(p.ToolInput.Command, func() (string, error) { return throttlePrefix(throttlePath) })
	if d == nil {
		return 0 // Decide has already named which of its paths it took.
	}

	var out hookOutput
	out.HookSpecificOutput.HookEventName = "PreToolUse"
	out.HookSpecificOutput.PermissionDecision = d.Permission
	out.HookSpecificOutput.PermissionDecisionReason = d.Reason
	if d.Command != "" {
		out.HookSpecificOutput.UpdatedInput = &updatedInput{Command: d.Command}
	}
	if err := json.NewEncoder(stdout).Encode(out); err != nil {
		trace("silent: encoding a %q decision: %v", d.Permission, err)
		return 0
	}
	return 0
}

// throttleTimeout bounds the one subprocess this tool runs. The hook holds up
// the Bash call it fires on, so a wedged probe has to cost a bounded pause and
// then silence.
const throttleTimeout = 5 * time.Second

// throttlePrefix asks local-throttle.sh for the platform prefix. An empty string
// with no error is the script's verdict that there is nothing to apply. An error
// means the probe never reached a verdict (the timeout above, a missing script,
// a failed fork, a signal), which Decide must tell apart from the verdict. The
// error carries the exec failure alone; the script's stderr goes to the trace.
func throttlePrefix(path string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), throttleTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "prefix") //nolint:gosec // G204: the path is this hook's own sibling script, passed by the entry point; no shell is involved
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	start := time.Now()
	if err := cmd.Run(); err != nil {
		trace("throttle probe failed after %s: %s prefix: %v: %s",
			time.Since(start).Round(time.Millisecond), path, err, strings.TrimSpace(stderr.String()))
		return "", fmt.Errorf("%s prefix: %w", path, err)
	}
	p := strings.TrimSpace(stdout.String())
	if p == "" {
		trace("throttle probe reports throttling off after %s: %s prefix",
			time.Since(start).Round(time.Millisecond), path)
	}
	return p, nil
}
