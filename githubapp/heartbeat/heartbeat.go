// Package heartbeat turns the progress of a process's long-lived loops into a
// liveness check.
//
// A loop registers with a Monitor and stamps its Beat at every step. The Monitor's
// Check fails once a loop has gone longer than its bound without a stamp. A failing
// check restarts the pod, so every external call a loop makes between two stamps must
// carry a timeout that sits inside the bound: otherwise a remote outage reads as a
// wedge and restarts every replica that shares the remote.
package heartbeat

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// DefaultBound is how long a loop may go between stamps before it counts as wedged.
// It clears the slowest step a stamping loop takes: a handful of sequential calls, each
// cut off at 85 seconds or less by its GitHub client, or at 60 seconds by the
// apiserver's default --request-timeout.
const DefaultBound = 15 * time.Minute

// Monitor tracks the registered loops. The zero value is ready to use, and a nil
// Monitor is valid: it registers nothing and its Check passes.
type Monitor struct {
	// Now is the clock; nil means time.Now.
	Now func() time.Time

	mu    sync.Mutex
	beats map[*Beat]struct{}
}

// Beat is one loop's registration. Its methods are safe on a nil Beat, where they do
// nothing.
type Beat struct {
	m     *Monitor
	name  string
	bound time.Duration
	due   time.Time // guarded by m.mu
}

// Register adds a loop, stamped as of now. The caller must Stop the Beat when the loop
// exits, or the Check fails once bound has passed.
func (m *Monitor) Register(name string, bound time.Duration) *Beat {
	if m == nil {
		return nil
	}
	b := &Beat{m: m, name: name, bound: bound}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.beats == nil {
		m.beats = make(map[*Beat]struct{})
	}
	m.beats[b] = struct{}{}
	b.due = m.now().Add(bound)
	return b
}

// Stamp records progress: the next stamp is due within the bound.
func (b *Beat) Stamp() { b.Expect(0) }

// Expect records progress ahead of a deliberate wait: the next stamp is due within the
// bound after wait has passed.
func (b *Beat) Expect(wait time.Duration) {
	if b == nil {
		return
	}
	b.m.mu.Lock()
	defer b.m.mu.Unlock()
	b.due = b.m.now().Add(max(wait, 0) + b.bound)
}

// Stop removes the loop from the Monitor.
func (b *Beat) Stop() {
	if b == nil {
		return
	}
	b.m.mu.Lock()
	defer b.m.mu.Unlock()
	delete(b.m.beats, b)
}

// Check fails when any registered loop is overdue. It has the signature of a
// controller-runtime healthz.Checker. The health endpoint withholds a check's error, so
// Check also logs the overdue loops.
func (m *Monitor) Check(*http.Request) error {
	overdue := m.overdue()
	if len(overdue) == 0 {
		return nil
	}
	msg := strings.Join(overdue, "; ")
	slog.Error("liveness check failed: a long-lived loop has stopped making progress", "loops", msg)
	return errors.New(msg)
}

func (m *Monitor) overdue() []string {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	var out []string
	for b := range m.beats {
		if late := now.Sub(b.due); late > 0 {
			out = append(out, fmt.Sprintf("%s: no progress, overdue by %s", b.name, late.Round(time.Second)))
		}
	}
	slices.Sort(out)
	return out
}

func (m *Monitor) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

type contextKey struct{}

// WithBeat returns a context carrying b, for a loop whose per-item work sits below the
// function that registered it.
func WithBeat(ctx context.Context, b *Beat) context.Context {
	return context.WithValue(ctx, contextKey{}, b)
}

// Stamp stamps the Beat ctx carries, if any.
func Stamp(ctx context.Context) { Expect(ctx, 0) }

// Expect calls Expect on the Beat ctx carries, if any.
func Expect(ctx context.Context, wait time.Duration) {
	b, _ := ctx.Value(contextKey{}).(*Beat)
	b.Expect(wait)
}
