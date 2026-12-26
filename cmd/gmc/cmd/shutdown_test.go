package main

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
	"time"

	"k8s.io/client-go/rest"
	certutil "k8s.io/client-go/util/cert"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
)

const shutdownTestTimeout = 60 * time.Second

func TestWebhookLinger_ServesWithoutKeepAliveUntilThePeriodEnds(t *testing.T) {
	port := freePort(t)
	server := newLingeringWebhookServer(webhook.NewServer(webhook.Options{Host: "127.0.0.1", Port: port, CertDir: writeServingCert(t)}))
	server.Register("/hook", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	// No informer is registered, so nothing dials this apiserver address.
	mgr, err := ctrl.NewManager(&rest.Config{Host: "127.0.0.1:1"}, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		WebhookServer:          server,
	})
	if err != nil {
		t.Fatal(err)
	}
	// The manager runs the server only once something has asked for it.
	mgr.GetWebhookServer()

	lingering, release := make(chan time.Duration, 1), make(chan time.Time)
	linger := newWebhookLinger(server)
	linger.after = func(d time.Duration) <-chan time.Time {
		lingering <- d
		return release
	}
	if err := mgr.Add(linger); err != nil {
		t.Fatal(err)
	}
	reconcilersStopped := make(chan struct{})
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		<-ctx.Done()
		close(reconcilersStopped)
		return nil
	})); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- mgr.Start(ctx) }()
	url := "https://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(port)) + "/hook"
	client := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // self-signed test server
		},
	}
	for deadline := time.Now().Add(shutdownTestTimeout); ; time.Sleep(10 * time.Millisecond) {
		var closes bool
		if closes, err = callWebhook(client, url); err == nil {
			if closes {
				t.Error("connection closed after a request before shutdown")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("webhook server never served: %v", err)
		}
	}
	<-mgr.Elected()

	cancel()
	select {
	case d := <-lingering:
		if d != webhookLingerPeriod {
			t.Errorf("lingered %s, want %s", d, webhookLingerPeriod)
		}
	case err := <-stopped:
		t.Fatalf("manager stopped without lingering: %v", err)
	case <-time.After(shutdownTestTimeout):
		t.Fatal("linger never started")
	}
	for end := time.Now().Add(500 * time.Millisecond); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		closes, err := callWebhook(client, url)
		if err != nil {
			t.Fatalf("admission request failed during the linger: %v", err)
		}
		if !closes {
			t.Fatal("connection left open for reuse during the linger")
		}
	}
	select {
	case <-reconcilersStopped:
		t.Error("reconcilers stopped during the linger")
	default:
	}

	close(release)
	select {
	case err := <-stopped:
		if err != nil {
			t.Errorf("manager stop: %v", err)
		}
	case <-time.After(shutdownTestTimeout):
		t.Fatal("manager did not stop after the linger")
	}
	if _, err := callWebhook(client, url); err == nil {
		t.Error("webhook server still serving after the manager stopped")
	}
}

// addRecordingManager records what is added to the manager it wraps.
type addRecordingManager struct {
	ctrl.Manager
	added []manager.Runnable
}

func (m *addRecordingManager) Add(r manager.Runnable) error {
	m.added = append(m.added, r)
	return m.Manager.Add(r)
}

func TestRegisterWebhooks_AddsTheLingerForTheManagersServer(t *testing.T) {
	server := newWebhookServer(&gmcFlags{}, nil)
	inner, err := ctrl.NewManager(&rest.Config{Host: "127.0.0.1:1"}, ctrl.Options{
		Scheme:        scheme,
		Metrics:       metricsserver.Options{BindAddress: "0"},
		WebhookServer: server,
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr := &addRecordingManager{Manager: inner}
	if err := registerWebhooks(mgr, &resolvedConfig{}, server); err != nil {
		t.Fatal(err)
	}
	for _, r := range mgr.added {
		if l, ok := r.(*webhookLinger); ok && l.server == server {
			return
		}
	}
	t.Errorf("no linger for the webhook server among %d added runnables", len(mgr.added))
}

func TestShutdownBudget_FitsTheChartGracePeriod(t *testing.T) {
	data, err := os.ReadFile("testdata/gmc-deployment.yaml")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^ *terminationGracePeriodSeconds: (\d+)$`).FindSubmatch(data)
	if m == nil {
		t.Fatal("no terminationGracePeriodSeconds in the chart's Deployment")
	}
	seconds, err := strconv.Atoi(string(m[1]))
	if err != nil {
		t.Fatal(err)
	}
	if grace := time.Duration(seconds) * time.Second; grace <= gracefulShutdownTimeout {
		t.Errorf("chart grants %s, want more than the %s shutdown budget", grace, gracefulShutdownTimeout)
	}
}

func writeServingCert(t *testing.T) (dir string) {
	t.Helper()
	dir = t.TempDir()
	certPEM, keyPEM, err := certutil.GenerateSelfSignedCertKey("localhost", []net.IP{net.IPv4(127, 0, 0, 1)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{"tls.crt": certPEM, "tls.key": keyPEM} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// callWebhook reports whether the server closed the connection after its response.
func callWebhook(client *http.Client, url string) (closes bool, err error) {
	resp, err := client.Get(url)
	if err != nil {
		return false, err
	}
	return resp.Close, resp.Body.Close()
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}
