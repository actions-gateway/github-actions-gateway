package main

import (
	"context"
	"net/http"
	"sync/atomic"
	"time"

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
// them, so reconcilers, caches and the webhook server keep running meanwhile.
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
