package utils

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// recordingKubectl puts a kubectl on PATH that logs its arguments to the returned
// file and fails any subcommand named in failing with stderr "stub: <sub> refused".
func recordingKubectl(t *testing.T, failing ...string) string {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	script := "#!/bin/sh\n" +
		"echo \"$*\" >> " + log + "\n" +
		"case \" " + strings.Join(failing, " ") + " \" in *\" $1 \"*) echo \"stub: $1 refused\" >&2; exit 1;; esac\n" +
		"echo \"stub: $1 ok\"\n"
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(script), 0o700); err != nil { //nolint:gosec // test fixture must be executable
		t.Fatalf("write fake kubectl: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

func readCalls(t *testing.T, log string) string {
	t.Helper()
	b, err := os.ReadFile(log) //nolint:gosec // G304: path is this test's own temp dir.
	if err != nil {
		t.Fatalf("read kubectl calls: %v", err)
	}
	return string(b)
}

func TestInstallMetricsServerAppliesThenPatches(t *testing.T) {
	log := recordingKubectl(t)
	if err := InstallMetricsServer("/cache/manifest.yaml"); err != nil {
		t.Fatalf("InstallMetricsServer: %v", err)
	}
	calls := readCalls(t, log)
	if !strings.HasPrefix(calls, "apply -f /cache/manifest.yaml\npatch deployment metrics-server ") ||
		!strings.Contains(calls, "--kubelet-insecure-tls") {
		t.Errorf("want an apply of the given manifest, then the TLS patch; got:\n%s", calls)
	}
}

func TestInstallMetricsServerReturnsEachFailure(t *testing.T) {
	for _, sub := range []string{"apply", "patch"} {
		t.Run(sub, func(t *testing.T) {
			recordingKubectl(t, sub)
			err := InstallMetricsServer("/cache/manifest.yaml")
			if err == nil || !strings.Contains(err.Error(), "stub: "+sub+" refused") {
				t.Errorf("want kubectl %s's stderr in the error, got: %v", sub, err)
			}
		})
	}
}

func TestWaitForMetricsAPI(t *testing.T) {
	log := recordingKubectl(t)
	if err := WaitForMetricsAPI(90 * time.Second); err != nil {
		t.Fatalf("WaitForMetricsAPI: %v", err)
	}
	want := "wait apiservice/v1beta1.metrics.k8s.io --for=condition=Available --timeout=1m30s\n"
	if got := readCalls(t, log); got != want {
		t.Errorf("kubectl calls = %q, want %q", got, want)
	}
}

func TestWaitForMetricsAPIFailureDescribesTheAPIService(t *testing.T) {
	recordingKubectl(t, "wait")
	err := WaitForMetricsAPI(time.Second)
	if err == nil {
		t.Fatal("want an error when the APIService never becomes Available")
	}
	for _, want := range []string{"stub: wait refused", "stub: describe ok"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
}
