package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/actions-gateway/github-actions-gateway/oomreporter/internal/cgroup"
	"github.com/actions-gateway/github-actions-gateway/oomreporter/internal/logreader"
	"github.com/actions-gateway/github-actions-gateway/oomreporter/internal/report"
)

const podUID = "1b4e28ba-2fa1-11d2-883f-0016d3cca427"

var runnerID = strings.Repeat("a", 64)

// mount is a node's cgroup mount with one pod of one container, and what to write its counts with.
func mount(t *testing.T) (dir string, counts func(pod, own string)) {
	t.Helper()
	dir = t.TempDir()
	write := func(name, data string) {
		path := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
		require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
	}
	const none = "oom 0\noom_kill 0\noom_group_kill 0\n"
	write("cgroup.controllers", "memory\n")
	pod := "kubepods/burstable/pod" + podUID
	for _, cg := range []string{"kubepods", "kubepods/burstable", "kubepods/besteffort", pod, pod + "/" + runnerID} {
		write(cg+"/memory.events", none)
		write(cg+"/memory.events.local", none)
	}
	write(pod+"/"+runnerID+"/memory.oom.group", "1\n")
	write(pod+"/"+runnerID+"/cgroup.stat", "nr_descendants 0\nnr_dying_descendants 0\n")
	return dir, func(podCounts, own string) {
		overwrite(t, filepath.Join(dir, pod, runnerID, "memory.events.local"), own)
		overwrite(t, filepath.Join(dir, pod, "memory.events"), podCounts)
	}
}

// overwrite puts data in the place of as many bytes in path. os.WriteFile truncates first, and on a
// slow disk an agent that polls can read the file empty until it gives up.
func overwrite(t *testing.T, path, data string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	require.NoError(t, err)
	defer func() { require.NoError(t, f.Close()) }()
	was, err := f.Stat()
	require.NoError(t, err)
	require.EqualValues(t, was.Size(), len(data), "it would leave some of what was there")
	_, err = f.WriteString(data)
	require.NoError(t, err)
}

// start runs o's agent until stop or the test's end, logging to t. done has what it returned.
func start(t *testing.T, o agentOptions, kube kubernetes.Interface) (stop func(), done <-chan error) {
	t.Helper()
	ctx, stop := context.WithCancel(t.Context())
	log := slog.New(slog.NewTextHandler(t.Output(), nil))
	result, ended := make(chan error, 1), make(chan struct{})
	go func() { defer close(ended); result <- o.run(ctx, kube, log) }()
	t.Cleanup(func() { stop(); <-ended })
	return stop, result
}

func info(t *testing.T, options string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mountinfo")
	require.NoError(t, os.WriteFile(path, fmt.Appendf(nil, "30 23 0:26 / /sys/fs/cgroup rw - cgroup2 cgroup2 %s\n", options), 0o600))
	return path
}

type request struct {
	method, path string
	body         corev1.ConfigMap
}

// server answers status to the first failing requests, and returns what it was sent.
func server(t *testing.T, failing int) (kubernetes.Interface, <-chan request) {
	t.Helper()
	got := make(chan request, 16)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		req := request{method: r.Method, path: r.URL.Path}
		if err == nil {
			err = json.Unmarshal(data, &req.body)
		}
		assert.NoError(t, err)
		w.Header().Set("Content-Type", "application/json")
		if failing--; failing >= 0 {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`)
		} else {
			_, _ = w.Write(data)
		}
		got <- req
	}))
	t.Cleanup(s.Close)
	kube, err := kubernetes.NewForConfig(&rest.Config{Host: s.URL, ContentConfig: rest.ContentConfig{ContentType: "application/json"}})
	require.NoError(t, err)
	return kube, got
}

func TestAgent_ReportsAKillAgainUntilTheReportIsThere(t *testing.T) {
	dir, counts := mount(t)
	counts("oom 1\noom_kill 1\noom_group_kill 1\n", "oom 1\noom_kill 1\noom_group_kill 1\n")
	kube, got := server(t, 1)
	o := agentOptions{node: "node-a", namespace: "oom", mount: dir, poll: 10 * time.Millisecond, mountinfo: info(t, "rw,nsdelegate")}
	stop, done := start(t, o, kube)
	reported := func() []report.Kill {
		select {
		case req := <-got:
			assert.Equal(t, http.MethodPut, req.method)
			assert.Equal(t, "/api/v1/namespaces/oom/configmaps/oom-report-node-a", req.path)
			assert.Equal(t, "oom-report-node-a", req.body.Name)
			assert.Empty(t, req.body.ResourceVersion, "it may not read the one there")
			kills, _, _, err := report.Decode(req.body.Data[report.Key])
			require.NoError(t, err)
			return kills
		case err := <-done:
			t.Fatalf("the agent stopped: %v", err)
		case <-time.After(20 * time.Second):
			t.Fatal("no report")
		}
		return nil
	}
	first := reported()
	require.Len(t, first, 1)
	assert.Equal(t, podUID, first[0].Pod)
	require.NotNil(t, first[0].Rise)
	assert.True(t, first[0].Rise.Late)
	assert.Equal(t, first, reported())

	counts("oom 2\noom_kill 2\noom_group_kill 2\n", "oom 2\noom_kill 2\noom_group_kill 2\n")
	second := reported()
	require.Len(t, second, 2)
	assert.Equal(t, first[0], second[0])
	require.NotNil(t, second[1].Rise)
	assert.False(t, second[1].Rise.Late)
	assert.Equal(t, []string{runnerID}, second[1].Rise.Containers)
	stop()
	require.NoError(t, <-done)
}

func TestAgent_ReportsTheLinesTheLogReaderSends(t *testing.T) {
	dir, _ := mount(t)
	kube, got := server(t, 0)
	sock, err := os.MkdirTemp("", "oom")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(sock) })
	sock = filepath.Join(sock, "s")
	o := agentOptions{node: "node-a", namespace: "oom", mount: dir, poll: 10 * time.Millisecond, mountinfo: info(t, "rw,nsdelegate"), socket: sock}
	stop, done := start(t, o, kube)
	line := report.Line{Pod: podUID, Container: runnerID, Level: cgroup.InPod, At: 1}
	s := &logreader.Sender{Path: sock}
	require.Eventually(t, func() bool { return s.Send(line) == nil }, 20*time.Second, 10*time.Millisecond)
	timeout := time.After(20 * time.Second)
	for {
		select {
		case req := <-got:
			_, lines, _, err := report.Decode(req.body.Data[report.Key])
			require.NoError(t, err)
			if len(lines) == 0 {
				continue
			}
			assert.Equal(t, []report.Line{line}, lines)
			stop()
			require.NoError(t, <-done)
			return
		case err := <-done:
			t.Fatalf("the agent stopped: %v", err)
		case <-timeout:
			t.Fatal("no report of the line")
		}
	}
}

func TestAgent_RefusesANodeItCannotCountOn(t *testing.T) {
	dir, _ := mount(t)
	for name, tc := range map[string]struct {
		o    agentOptions
		want string
	}{
		"with local events":     {agentOptions{mount: dir, mountinfo: info(t, "rw,memory_localevents")}, "memory_localevents"},
		"with no cgroups":       {agentOptions{mount: t.TempDir(), mountinfo: info(t, "rw")}, "not a cgroup v2 mount"},
		"with no mount info":    {agentOptions{mount: dir, mountinfo: filepath.Join(dir, "none")}, "none"},
		"with no such root":     {agentOptions{mount: dir, root: "kubepods.slice", mountinfo: info(t, "rw")}, "pods' root kubepods.slice"},
		"with another's a root": {agentOptions{mount: dir, root: "system.slice", mountinfo: info(t, "rw")}, "not named as"},
	} {
		t.Run(name, func(t *testing.T) {
			require.ErrorContains(t, tc.o.run(t.Context(), nil, noLog), tc.want)
		})
	}
}

func TestAgent_StopsWhereTheCgroupsGo(t *testing.T) {
	dir, _ := mount(t)
	kube, _ := server(t, 0)
	o := agentOptions{node: "node-a", namespace: "oom", mount: dir, poll: 5 * time.Millisecond, mountinfo: info(t, "rw")}
	done := make(chan error)
	go func() { done <- o.run(t.Context(), kube, noLog) }()
	time.Sleep(50 * time.Millisecond)
	require.NoError(t, os.RemoveAll(filepath.Join(dir, "kubepods")))
	select {
	case err := <-done:
		require.ErrorIs(t, err, os.ErrNotExist)
	case <-time.After(20 * time.Second):
		t.Fatal("it goes on")
	}
}

func TestTakeLines_WritesEachNewLine(t *testing.T) {
	lines := make(chan report.Line)
	var got [][]report.Line
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); takeLines(ctx, lines, func(l []report.Line) { got = append(got, l) }) }()
	a := report.Line{Pod: "1b4e28ba-2fa1-11d2-883f-0016d3cca427", Container: strings.Repeat("a", 64), Level: cgroup.PodLevel, At: 1}
	b := a
	b.At = 2
	lines <- a
	lines <- a
	lines <- b
	cancel()
	<-done
	assert.Equal(t, [][]report.Line{{a}, {a, b}}, got)
}
