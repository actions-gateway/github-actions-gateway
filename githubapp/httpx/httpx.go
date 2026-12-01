// Package httpx provides bounded-by-default HTTP clients.
//
// http.DefaultClient, and a bare &http.Client{}, has no timeout: a peer that
// accepts the connection and never sends response headers wedges the calling
// goroutine (a listener acquiring a job, a controller reconcile) until the OS
// TCP timeout, minutes later.
//
// Production code making short request/response calls (the GitHub REST and
// OAuth APIs, the GitHub meta IP-range endpoint, the broker control plane) must
// build its client with NewClient. The one exception is the broker long-poll,
// bounded by a transport-level ResponseHeaderTimeout instead: see
// broker.NewHTTPClient.
//
// RateLimitError and UnauthorizedError are declared here once and aliased by
// the broker and scaleset packages, so a caller spanning both protocols matches
// one type.
package httpx

import (
	"net/http"
	"time"
)

// DefaultTimeout bounds the entire request lifecycle — connection, any
// redirects, and reading the response body — for a NewClient client. It is
// generous enough for a slow-but-healthy GitHub REST call yet far below the
// multi-minute OS TCP timeout that would otherwise wedge the caller.
const DefaultTimeout = 30 * time.Second

// DefaultResponseHeaderTimeout bounds the wait for response headers after the
// request is written. It fails a black-holed connection sooner — and with a
// clearer error — than the overall Timeout alone, and is the analogue of the
// broker long-poll client's ResponseHeaderTimeout for short calls.
const DefaultResponseHeaderTimeout = 10 * time.Second

// NewClient returns an *http.Client tuned for short, bounded request/response
// calls. It clones http.DefaultTransport (preserving proxy, TLS, and
// connection-pool defaults), sets ResponseHeaderTimeout to
// DefaultResponseHeaderTimeout, and sets an overall Timeout of DefaultTimeout.
//
// Each call returns a fresh client with its own transport (and therefore its
// own connection pool). Construct it once per long-lived component and reuse it,
// exactly as you would http.DefaultClient.
func NewClient() *http.Client {
	return NewClientWithTimeout(DefaultTimeout)
}

// NewClientWithTimeout is NewClient with a caller-chosen overall Timeout. A
// non-positive timeout selects DefaultTimeout, so the result is always bounded.
func NewClientWithTimeout(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = DefaultResponseHeaderTimeout
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
	}
}
