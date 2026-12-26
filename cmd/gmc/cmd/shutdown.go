package main

import (
	"context"
	"net/http"
	"sync/atomic"
	"time"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
)

const (
	// webhookLingerPeriod is how long the webhook listener stays open after SIGTERM,
	// so an apiserver whose node still routes to this pod gets an answer.
	webhookLingerPeriod = 5 * time.Second
	// gracefulShutdownTimeout bounds the whole shutdown, linger included. An
	// admission request in flight when the listener closes has up to the 10s
	// webhook timeout left. The chart's terminationGracePeriodSeconds must stay
	// above it, or SIGKILL lands before the leader lease is released.
	gracefulShutdownTimeout = 15 * time.Second
)

// webhookLinger holds manager shutdown open for a period after the manager context
// is cancelled. The manager stops non-leader-election runnables first and waits for
// them, so the leader's reconcilers, caches and the webhook server keep running
// meanwhile. A non-leader-election runnable the webhooks depend on would stop at
// once; add it through servingManager.
type webhookLinger struct {
	server *lingeringWebhookServer
	after  func(time.Duration) <-chan time.Time
}

func newWebhookLinger(server *lingeringWebhookServer) *webhookLinger {
	return &webhookLinger{server: server, after: time.After}
}

// Start implements manager.Runnable.
func (l *webhookLinger) Start(ctx context.Context) error {
	<-ctx.Done()
	l.server.lingering.Store(true)
	setupLog.Info("Holding the webhook server open while endpoint removal propagates", "period", webhookLingerPeriod.String())
	<-l.after(webhookLingerPeriod)
	return nil
}

// NeedLeaderElection implements manager.LeaderElectionRunnable: a standby replica
// serves admission too, and only this group stops ahead of the webhook server.
func (l *webhookLinger) NeedLeaderElection() bool { return false }

// lingeringWebhookServer is a webhook.Server that, once lingering, closes each
// connection after its response. The apiserver pools connections, and one still
// pooled when the listener closes fails the request sent on it with EOF.
type lingeringWebhookServer struct {
	webhook.Server
	lingering atomic.Bool
	// stopped is closed once the server has finished serving.
	stopped chan struct{}
}

func newLingeringWebhookServer(server webhook.Server) *lingeringWebhookServer {
	return &lingeringWebhookServer{Server: server, stopped: make(chan struct{})}
}

// Start implements webhook.Server.
func (s *lingeringWebhookServer) Start(ctx context.Context) error {
	defer close(s.stopped)
	return s.Server.Start(ctx)
}

// Register implements webhook.Server.
func (s *lingeringWebhookServer) Register(path string, hook http.Handler) {
	s.Server.Register(path, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.lingering.Load() {
			w.Header().Set("Connection", "close")
		}
		hook.ServeHTTP(w, r)
	}))
}

// servingManager is a manager whose Add keeps a non-leader-election runnable going
// through shutdown until the webhook server stops. Use it for whatever maintains
// in-memory state the webhooks decide from: stopped at SIGTERM, that state freezes
// while the pod still answers admission requests.
type servingManager struct {
	ctrl.Manager
	server *lingeringWebhookServer
}

// Add implements manager.Manager.
func (m *servingManager) Add(r manager.Runnable) error {
	return m.Manager.Add(&servingRunnable{runnable: r, serverStopped: m.server.stopped})
}

type servingRunnable struct {
	runnable      manager.Runnable
	serverStopped <-chan struct{}
}

// Start implements manager.Runnable. It returns when ctx is cancelled although the
// runnable is still going: the manager waits for this group before it stops the
// webhook server, so waiting here for the server would deadlock.
func (r *servingRunnable) Start(ctx context.Context) error {
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	go func() {
		<-r.serverStopped
		cancel()
	}()
	done := make(chan error, 1)
	go func() { done <- r.runnable.Start(runCtx) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return nil
	}
}

// NeedLeaderElection implements manager.LeaderElectionRunnable: every replica serves
// admission.
func (r *servingRunnable) NeedLeaderElection() bool { return false }
