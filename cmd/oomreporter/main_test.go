package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"
)

var noLog = slog.New(slog.DiscardHandler)

func env(vars map[string]string) func(string) string { return func(k string) string { return vars[k] } }

// tried runs args with no cluster to reach, and returns what stopped it.
func tried(vars map[string]string, args ...string) error {
	return run(context.Background(), args, env(vars), func() (*rest.Config, error) { return &rest.Config{Host: "http://127.0.0.1:1"}, nil }, noLog)
}

func TestRun_RefusesWhatItCannotRunWith(t *testing.T) {
	const agents = "-agents=app=agent"
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"no mode":                          {nil, "want a mode"},
		"another mode":                     {[]string{"sidecar"}, `not "sidecar"`},
		"an argument":                      {[]string{"agent", "node-a"}, `unexpected argument "node-a"`},
		"another flag":                     {[]string{"agent", "-agents=a=b"}, "not defined"},
		"an agent with no node":            {[]string{"agent", "-report-namespace=oom"}, "want -node"},
		"an agent with no namespace":       {[]string{"agent", "-node=node-a"}, "want -node and -report-namespace"},
		"an agent that never polls":        {[]string{"agent", "-node=node-a", "-report-namespace=oom", "-every=0s"}, "-every above 0"},
		"a log reader with no socket":      {[]string{"logreader", "-pods-root=kubepods.slice"}, "want -log-socket"},
		"a log reader with no root":        {[]string{"logreader", "-log-socket=/s"}, "want -log-socket and -pods-root"},
		"a log reader that never reads":    {[]string{"logreader", "-log-socket=/s", "-pods-root=kubepods.slice", "-every=0s"}, "-every above 0"},
		"a controller with no namespace":   {[]string{"controller", agents, "-all-namespaces"}, "want -report-namespace"},
		"a controller with no agents":      {[]string{"controller", "-report-namespace=oom", "-all-namespaces"}, "want -agents"},
		"a controller with a range of one": {[]string{"controller", "-report-namespace=oom", "-agents=app in (a,b)", "-all-namespaces"}, "want -agents"},
		"a controller with a range too":    {[]string{"controller", "-report-namespace=oom", "-agents=app=a,b in (c)", "-all-namespaces"}, "want -agents"},
		"a controller with half a label":   {[]string{"controller", "-report-namespace=oom", "-agents=app=a=b", "-all-namespaces"}, "-agents:"},
		"a controller with nowhere":        {[]string{"controller", "-report-namespace=oom", agents}, "want one of -namespaces"},
		"a controller with only commas":    {[]string{"controller", "-report-namespace=oom", agents, "-namespaces= ,"}, "want one of -namespaces"},
		"a controller with everywhere too": {[]string{"controller", "-report-namespace=oom", agents, "-namespaces=a", "-all-namespaces"}, "want one of -namespaces"},
	} {
		t.Run(name, func(t *testing.T) {
			require.ErrorContains(t, tried(nil, tc.args...), tc.want)
		})
	}
}

func TestRun_HelpIsNoFailure(t *testing.T) {
	require.NoError(t, tried(nil, "agent", "-h"))
}

// Each old name sets the flag it was renamed to: these fail on the new name's check.
func TestRun_TakesTheOldNames(t *testing.T) {
	const agents = "-agents=app=agent"
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"the agent's -poll":              {[]string{"agent", "-node=node-a", "-namespace=oom", "-poll=0s"}, "-every above 0"},
		"the log reader's -socket":       {[]string{"logreader", "-socket=/s", "-pods-root=kubepods.slice", "-every=0s"}, "-every above 0"},
		"the controller's -namespace":    {[]string{"controller", "-namespace=oom", agents}, "want one of -namespaces"},
		"the agent's -namespace, absent": {[]string{"agent", "-node=node-a", "-poll=1s"}, "want -node and -report-namespace"},
	} {
		t.Run(name, func(t *testing.T) {
			require.ErrorContains(t, tried(nil, tc.args...), tc.want)
		})
	}
}

func TestUsage_LeavesTheOldNamesOut(t *testing.T) {
	for mode, names := range map[string]struct{ shown, hidden []string }{
		"agent":      {[]string{"-report-namespace", "-every", "-log-socket"}, []string{"-namespace ", "-poll"}},
		"logreader":  {[]string{"-log-socket", "-every"}, []string{"-socket "}},
		"controller": {[]string{"-report-namespace", "-namespaces"}, []string{"-namespace "}},
	} {
		flags := flag.NewFlagSet(mode, flag.ContinueOnError)
		switch mode {
		case "agent":
			agentFlags(flags, env(nil))
		case "logreader":
			logReaderFlags(flags)
		case "controller":
			controllerFlags(flags, env(nil))
		}
		var out strings.Builder
		usage(flags, &out)
		for _, name := range names.shown {
			assert.Contains(t, out.String(), "  "+name, mode)
		}
		for _, name := range names.hidden {
			assert.NotContains(t, out.String(), "  "+name, mode)
		}
	}
}

func TestRun_TakesItsPlaceFromTheEnvironment(t *testing.T) {
	vars := map[string]string{"NODE_NAME": "node-a", "POD_NAMESPACE": "oom"}
	err := tried(vars, "agent", "-cgroup-mount="+t.TempDir())
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "want -node")
	require.ErrorContains(t, tried(vars, "controller", "-agents=app=agent"), "want one of -namespaces")
}

func TestRun_NeedsAClusterItCanReach(t *testing.T) {
	for _, args := range [][]string{{"agent", "-node=node-a", "-report-namespace=oom"}, {"controller", "-report-namespace=oom", "-agents=app=agent", "-all-namespaces"}} {
		bad := func() (*rest.Config, error) { return &rest.Config{Host: "http://[::1"}, nil }
		require.ErrorContains(t, run(t.Context(), args, env(nil), bad, noLog), "host must be a URL")
	}
}

func TestRun_NeedsACluster(t *testing.T) {
	none := errors.New("no cluster")
	err := run(t.Context(), []string{"agent"}, env(nil), func() (*rest.Config, error) { return nil, none }, noLog)
	require.ErrorIs(t, err, none)
}

// The log reader has no token, so it must start with no cluster to reach.
func TestRun_TheLogReaderNeedsNoCluster(t *testing.T) {
	none := errors.New("no cluster")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := run(ctx, []string{"logreader", "-log-socket=/s", "-pods-root=kubepods.slice"}, env(nil), func() (*rest.Config, error) { return nil, none }, noLog)
	assert.NoError(t, err)
}
