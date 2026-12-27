package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	gmcv2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/actions-gateway/github-actions-gateway/githubapp/heartbeat"
	"github.com/actions-gateway/github-actions-gateway/githubapp/httpx"
	appsv1 "k8s.io/api/apps/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// IPRangeCache holds the most recently fetched GitHub IP CIDRs and storage account
// names. Reconcilers read it in memory on every reconcile while IPRangeReconciler refreshes it, so a slow
// or unreachable api.github.com/meta cannot stall the reconciler queue.
//
// Reconcile paths must tolerate an empty Snapshot. At startup the cache holds
// only what IPRangeStore seeded, which may be nothing, until
// IPRangeReconciler.Start completes its initial fetch; any NetworkPolicies
// created with an empty snapshot are patched once that fetch lands.
type IPRangeCache struct {
	mu    sync.RWMutex
	cidrs []net.IPNet
	// lastRefresh is the wall-clock time of the most recent successful IP-range
	// fetch (zero until the first completes). The ActionsGateway EgressRulesStale
	// condition is derived from it: a refresh loop that has stalled past the
	// staleness window means GitHub may have rotated ranges out from under a frozen
	// allowlist. Guarded by mu alongside cidrs.
	lastRefresh time.Time
	// seedExpiry is when a set restored by Seed stops being served. Zero for
	// a set a fetch returned. Guarded by mu.
	seedExpiry time.Time
	// blobHosts is the last storage account list a fetch or the persisted copy named.
	// Guarded by mu.
	blobHosts []string
	// blobHostsAt is when GitHub last named blobHosts; zero while it is empty. It falls
	// behind lastRefresh when a response carries ranges but no accounts. Guarded by mu.
	blobHostsAt time.Time
	// blobHostsChanged is closed, and replaced, when blobHosts changes. Nil until
	// someone waits. Guarded by mu.
	blobHostsChanged chan struct{}
	// now reads the clock for seedExpiry; nil uses time.Now.
	now func() time.Time
}

// BlobHosts returns a copy of GitHub's published storage account hostnames, sorted;
// empty until a list has loaded. Unlike Snapshot it outlives a seed's expiry: a
// standby seeded at its own start would otherwise drop every account from FQDN-mode
// policies on taking over, until its first fetch.
func (c *IPRangeCache) BlobHosts() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return slices.Clone(c.blobHosts)
}

// SetBlobHosts replaces the storage account list with one GitHub named at namedAt, and
// reports whether the accounts changed. It ignores an empty list, so a response without
// the key keeps the last known one, and a list older than the one held.
func (c *IPRangeCache) SetBlobHosts(hosts []string, namedAt time.Time) bool {
	hosts = normalizeBlobHosts(hosts)
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(hosts) == 0 || namedAt.Before(c.blobHostsAt) {
		return false
	}
	c.blobHostsAt = namedAt
	if slices.Equal(hosts, c.blobHosts) {
		return false
	}
	c.blobHosts = hosts
	if c.blobHostsChanged != nil {
		close(c.blobHostsChanged)
		c.blobHostsChanged = nil
	}
	return true
}

// BlobHostsNamedAt returns when GitHub last named the storage accounts held, and
// whether any are.
func (c *IPRangeCache) BlobHostsNamedAt() (time.Time, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.blobHostsAt, len(c.blobHosts) > 0
}

// BlobHostsChanged returns a channel closed at the next change to BlobHosts.
func (c *IPRangeCache) BlobHostsChanged() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.blobHostsChanged == nil {
		c.blobHostsChanged = make(chan struct{})
	}
	return c.blobHostsChanged
}

// Snapshot returns a copy of the currently cached CIDRs. Safe to call
// concurrently; the returned slice is owned by the caller.
// A seeded set past its expiry reads as empty, as before any fetch.
func (c *IPRangeCache) Snapshot() []net.IPNet {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if !c.seedExpiry.IsZero() && !c.clock().Before(c.seedExpiry) {
		return []net.IPNet{}
	}
	out := make([]net.IPNet, len(c.cidrs))
	copy(out, c.cidrs)
	return out
}

// Set replaces the cached CIDRs with a copy of the provided slice.
// Called by IPRangeReconciler after each successful fetch.
func (c *IPRangeCache) Set(cidrs []net.IPNet) {
	out := make([]net.IPNet, len(cidrs))
	copy(out, cidrs)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cidrs = out
	c.seedExpiry = time.Time{}
}

// Seed fills the cache with a set restored from IPRangeStore, stamping fetchedAt as
// its last refresh so EgressRulesStale measures the age of the ranges in force rather
// than of the restart. Snapshot serves the set until expires or until Set replaces it.
// It reports false, changing nothing, when the cache already holds a set as recent.
func (c *IPRangeCache) Seed(cidrs []net.IPNet, fetchedAt, expires time.Time) bool {
	out := make([]net.IPNet, len(cidrs))
	copy(out, cidrs)
	c.mu.Lock()
	defer c.mu.Unlock()
	if !fetchedAt.After(c.lastRefresh) {
		return false
	}
	c.cidrs = out
	c.lastRefresh = fetchedAt
	c.seedExpiry = expires
	return true
}

func (c *IPRangeCache) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// MarkRefreshed records the time of a successful IP-range refresh. Called by
// IPRangeReconciler after each successful fetch so the ActionsGateway reconciler
// can detect a stalled refresh cycle and report EgressRulesStale. Kept
// separate from Set so the timestamp tracks fetch success, not CIDR mutation.
func (c *IPRangeCache) MarkRefreshed(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastRefresh = t
}

// LastRefresh returns the time of the most recent successful refresh and whether
// any refresh has completed yet (false, before the first fetch, means staleness
// cannot be asserted).
func (c *IPRangeCache) LastRefresh() (time.Time, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.lastRefresh, !c.lastRefresh.IsZero()
}

// GitHubMeta is what the GMC reads from a GitHub /meta response.
type GitHubMeta struct {
	// CIDRs is the merged api, actions and web ranges.
	CIDRs []net.IPNet
	// BlobHosts is the storage account hostnames under domains.actions. Empty means
	// the response named none, which is not a statement that GitHub uses none.
	BlobHosts []string
	// BlobHostsAt is when GitHub named BlobHosts. Zero means with CIDRs.
	BlobHostsAt time.Time
}

// GitHubIPRangeFetcher fetches the current GitHub IP ranges and storage accounts.
// The default implementation calls https://api.github.com/meta.
// Tests inject a stub that returns a fixed set.
type GitHubIPRangeFetcher interface {
	FetchIPRanges(ctx context.Context) (GitHubMeta, error)
}

// HTTPGitHubIPRangeFetcher is the production fetcher that calls api.github.com/meta.
type HTTPGitHubIPRangeFetcher struct {
	// Client makes the meta API call. nil uses a bounded httpx.NewClient()
	// so a slow api.github.com cannot wedge the reconcile.
	Client *http.Client
	APIURL string // override in tests; default "https://api.github.com"

	// AttemptTimeout bounds a single FetchIPRanges call (one retry attempt).
	// Zero selects defaultFetchAttemptTimeout. See FetchIPRanges.
	AttemptTimeout time.Duration

	// now reads the clock for rate-limit reset arithmetic; nil uses time.Now.
	now func() time.Time
}

// defaultFetchAttemptTimeout bounds one /meta fetch attempt. The reconcileInitial
// backoff loop retries FetchIPRanges on failure; without a per-attempt
// deadline a stalled attempt would burn the client's full overall Timeout
// (httpx.DefaultTimeout, 30s) before the backoff can retry. A tighter per-attempt
// cap cuts a black-holed attempt quickly so several retries fit inside one
// overall budget. It is the per-attempt analogue of, and sits below, the client's
// overall Timeout.
const defaultFetchAttemptTimeout = 10 * time.Second

// defaultIPRangeClient is the bounded fallback used when Client is nil. Shared
// so the nil path does not allocate a connection pool per refresh.
var defaultIPRangeClient = httpx.NewClient()

type githubMetaResponse struct {
	// API is the api.github.com origin range; required for installation token
	// exchange, runner registration-token, and rerun-failed-jobs calls.
	API []string `json:"api"`
	// Actions is the Azure Pipelines range that fronts the broker
	// (pipelinesghubeus*.actions.githubusercontent.com) and the
	// *.actions.githubusercontent.com job log/blob endpoints.
	Actions []string `json:"actions"`
	// Web includes codeload/objects.githubusercontent.com, used by checkout
	// and any actions/cache I/O.
	Web []string `json:"web"`
	// Domains is decoded on its own by publishedBlobHosts.
	Domains json.RawMessage `json:"domains"`
}

// FetchIPRanges fetches GitHub Actions IP ranges and storage accounts from the GitHub
// meta API.
func (f *HTTPGitHubIPRangeFetcher) FetchIPRanges(ctx context.Context) (GitHubMeta, error) {
	apiURL := f.APIURL
	if apiURL == "" {
		apiURL = "https://api.github.com"
	}
	hc := f.Client
	if hc == nil {
		hc = defaultIPRangeClient
	}

	// Bound this single attempt below the client's overall Timeout so a stalled
	// fetch is cut quickly and the backoff can retry within the overall
	// budget instead of burning the whole client Timeout on one black-holed
	// attempt.
	attemptTimeout := f.AttemptTimeout
	if attemptTimeout <= 0 {
		attemptTimeout = defaultFetchAttemptTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, attemptTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL+"/meta", nil)
	if err != nil {
		return GitHubMeta{}, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := hc.Do(req)
	if err != nil {
		return GitHubMeta{}, fmt.Errorf("fetch GitHub meta: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if isMetaRateLimit(resp) {
		now := time.Now
		if f.now != nil {
			now = f.now
		}
		return GitHubMeta{}, fmt.Errorf("GitHub meta returned %d: %w", resp.StatusCode, metaRateLimitError(resp.Header, now()))
	}
	if resp.StatusCode != http.StatusOK {
		return GitHubMeta{}, fmt.Errorf("GitHub meta returned %d", resp.StatusCode)
	}

	return ParseGitHubMeta(resp.Body)
}

// ParseGitHubMeta reads a GitHub /meta response body into the merged CIDR set and the
// storage accounts the GMC allowlists. Malformed entries are skipped.
func ParseGitHubMeta(r io.Reader) (GitHubMeta, error) {
	var meta githubMetaResponse
	if err := json.NewDecoder(r).Decode(&meta); err != nil {
		return GitHubMeta{}, fmt.Errorf("decode response: %w", err)
	}

	// Merge the api, actions, and web ranges. Each covers a distinct GitHub
	// endpoint family that the AGC or worker pods must reach: api.github.com
	// (token exchange, runner registration), *.actions.githubusercontent.com
	// (broker, job logs), and codeload/objects.githubusercontent.com (checkout,
	// cache). Restricting egress to any single range silently breaks one of them.
	combined := make([]string, 0, len(meta.API)+len(meta.Actions)+len(meta.Web))
	combined = append(combined, meta.API...)
	combined = append(combined, meta.Actions...)
	combined = append(combined, meta.Web...)
	cidrs := make([]net.IPNet, 0, len(combined))
	for _, s := range combined {
		_, cidr, err := net.ParseCIDR(s)
		if err != nil {
			continue
		}
		cidrs = append(cidrs, *cidr)
	}
	return GitHubMeta{CIDRs: cidrs, BlobHosts: publishedBlobHosts(meta.Domains)}, nil
}

// isMetaRateLimit reports whether a /meta response is a GitHub rate limit. A 429
// always is. A 403 is only when it carries GitHub's rate-limit evidence — a
// Retry-After or X-RateLimit-* header, or a body naming a rate limit, which GitHub
// documents for both primary and secondary limits — so a forward proxy's 403
// stays on the ordinary backoff.
func isMetaRateLimit(resp *http.Response) bool {
	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		return true
	case http.StatusForbidden:
	default:
		return false
	}
	if resp.Header.Get("Retry-After") != "" || resp.Header.Get("X-RateLimit-Remaining") != "" || resp.Header.Get("X-RateLimit-Reset") != "" {
		return true
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return strings.Contains(strings.ToLower(string(body)), "rate limit")
}

// metaRateLimitError reads GitHub's rate-limit headers off a 403 or 429 from the
// unauthenticated /meta endpoint, where either status means a primary or secondary
// rate limit. RetryAfter follows GitHub's documented order: Retry-After seconds
// when present, else the time until X-RateLimit-Reset (UTC epoch seconds) when
// X-RateLimit-Remaining is 0, else -1 for no hint.
func metaRateLimitError(h http.Header, now time.Time) *httpx.RateLimitError {
	if rl := httpx.ParseRateLimitError("", h); rl.RetryAfter >= 0 {
		return rl
	}
	if h.Get("X-RateLimit-Remaining") == "0" {
		if reset, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			// The header has whole-second resolution; the extra second lands the retry
			// after the reset rather than inside its final second.
			return &httpx.RateLimitError{RetryAfter: max(time.Unix(reset, 0).Sub(now)+time.Second, 0)}
		}
	}
	return &httpx.RateLimitError{RetryAfter: -1}
}

// Default bounds for the initial-fetch retry loop in Start. See reconcileInitial.
const (
	defaultInitialBackoff = 1 * time.Second
	defaultMaxBackoff     = 30 * time.Second
)

// Bounds on a rate-limited retry wait. The floor is GitHub's "wait at least one
// minute" for a limit with no header hint; the ceiling is the length of the
// primary-limit window, which caps a skewed clock or a malformed header.
const (
	minRateLimitWait = 1 * time.Minute
	maxRateLimitWait = 1 * time.Hour
)

// IPRangeReconciler is a controller-runtime Runnable that periodically
// refreshes NetworkPolicy egress rules for all managed ActionsGateway CRs.
//
// If Cache is non-nil, each successful fetch updates it. The gateway and
// EgressProxy reconcilers read from the same cache instead of fetching on every reconcile.
type IPRangeReconciler struct {
	client.Client
	Fetcher  GitHubIPRangeFetcher
	Cache    *IPRangeCache
	Interval time.Duration
	Log      *slog.Logger
	// Metrics, when non-nil, counts each successful NetworkPolicy patch via
	// actions_gateway_ip_range_updates_total. Optional so tests can omit it.
	Metrics *Metrics
	// Store, when non-nil, persists each successful fetch so a restart can seed the
	// cache before its first fetch.
	Store *IPRangeStore
	// Liveness tracks the refresh loop while this replica runs it. Nil disables it.
	Liveness *heartbeat.Monitor

	// APIServerCIDRs scopes the rebuilt direct-egress AGC NetworkPolicy's apiserver
	// rule, so a refresh preserves the operator's apiserver scoping rather than
	// resetting it to any-destination. Mirror of ActionsGatewayV2Reconciler.APIServerCIDRs;
	// empty keeps the rule any-destination (the secure default).
	APIServerCIDRs []string

	// V2Enabled gates the v2 NetworkPolicy refresh passes (EgressProxy and v2
	// ActionsGateway direct egress). It is set from the startup v2 CRD
	// detection (V2Installed): without the actions-gateway.com/v2
	// CRDs, listing those kinds would fail with "no matches for kind" on every
	// tick. When false, the passes are skipped entirely.
	V2Enabled bool

	// InitialBackoff and MaxBackoff bound the capped exponential backoff that
	// retries the initial fetch in Start (see reconcileInitial). Zero selects
	// defaultInitialBackoff / defaultMaxBackoff; tests set small values.
	InitialBackoff time.Duration
	MaxBackoff     time.Duration

	// after starts a retry wait in reconcileInitial; nil uses time.After.
	after func(time.Duration) <-chan time.Time
}

// Start implements manager.Runnable. It runs until ctx is cancelled.
func (r *IPRangeReconciler) Start(ctx context.Context) error {
	interval := r.Interval
	if interval == 0 {
		interval = 24 * time.Hour
	}
	log := r.Log
	if log == nil {
		log = slog.Default()
	}

	beat := r.Liveness.Register("GitHub IP-range refresh", heartbeat.DefaultBound)
	defer beat.Stop()
	ctx = heartbeat.WithBeat(ctx, beat)

	// Run an initial reconcile immediately, retrying with backoff until the
	// first fetch succeeds, then refresh on each tick.
	r.reconcileInitial(ctx, log)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		heartbeat.Expect(ctx, interval)
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			_ = r.reconcileAll(ctx, log)
		}
	}
}

// reconcileInitial runs reconcileAll, retrying with capped exponential backoff
// until the first fetch succeeds or ctx is cancelled. Until that fetch lands every
// managed proxy NetworkPolicy's GitHub allowlist is empty, and the periodic
// Interval is 24h, so waiting for it would leave egress broken for a day
// (docs/design/02-architecture.md § 2.1, IP Range Reconciler).
//
// A rate-limited fetch waits as rateLimitWait directs instead of on the backoff
// cadence: /meta is unauthenticated, so its budget is 60 calls an hour per source
// IP, and a 30s retry would spend each new window's budget before it could
// succeed.
func (r *IPRangeReconciler) reconcileInitial(ctx context.Context, log *slog.Logger) {
	initial := r.InitialBackoff
	if initial <= 0 {
		initial = defaultInitialBackoff
	}
	maxBackoff := r.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = defaultMaxBackoff
	}
	after := r.after
	if after == nil {
		after = time.After
	}

	backoff := initial
	rateLimitBackoff := minRateLimitWait
	for {
		err := r.reconcileAll(ctx, log)
		if err == nil {
			return
		}
		wait := backoff
		var rl *httpx.RateLimitError
		if errors.As(err, &rl) {
			wait = rateLimitWait(rl.RetryAfter, rateLimitBackoff)
			if rl.RetryAfter < 0 {
				rateLimitBackoff = min(2*rateLimitBackoff, maxRateLimitWait)
			}
			log.Warn("GitHub IP-range fetch rate limited; waiting before retry", "wait", wait.String())
		} else {
			log.Warn("retrying initial GitHub IP-range fetch", "backoff", backoff.String())
			if backoff < maxBackoff {
				backoff = min(2*backoff, maxBackoff)
			}
		}
		heartbeat.Expect(ctx, wait)
		select {
		case <-ctx.Done():
			return
		case <-after(wait):
		}
	}
}

// rateLimitWait returns the wait before retrying a rate-limited fetch: the
// server's hint clamped to [minRateLimitWait, maxRateLimitWait], or fallback when
// the response carried none (hint < 0).
func rateLimitWait(hint, fallback time.Duration) time.Duration {
	if hint < 0 {
		return fallback
	}
	return min(max(hint, minRateLimitWait), maxRateLimitWait)
}

// ReconcileNow triggers an immediate reconciliation of all ActionsGateway CRs.
// Intended for use in integration tests.
func (r *IPRangeReconciler) ReconcileNow(ctx context.Context) {
	_ = r.reconcileAll(ctx, slog.Default())
}

// reconcileAll fetches the current GitHub IP ranges, updates the cache, and
// patches every managed proxy NetworkPolicy. It returns an error if the fetch
// or the ActionsGateway list fails — the two cases that leave no NetworkPolicy
// patched, which reconcileInitial retries. Per-CR patch failures are logged but
// not returned: the next tick and the per-CR reconcile recover individual CRs,
// and one bad CR must not block the retry loop from completing.
func (r *IPRangeReconciler) reconcileAll(ctx context.Context, log *slog.Logger) error {
	heartbeat.Stamp(ctx)
	r.seedWhatIsMissing(ctx, log)
	meta, err := r.Fetcher.FetchIPRanges(ctx)
	cidrs := meta.CIDRs
	if err == nil && len(cidrs) == 0 {
		// Treated as a bad response (/meta published 8,418 api/actions/web ranges when
		// measured 2026-11-01): taking it would blank the cache while EgressRulesStale
		// reads RefreshCurrent.
		err = errors.New("GitHub meta returned no usable IP ranges")
	}
	if err != nil {
		log.Error("failed to fetch GitHub IP ranges", "error", err)
		return err
	}
	if len(meta.BlobHosts) == 0 {
		log.Warn("GitHub meta named no storage accounts under domains.actions; keeping the last known list")
	}
	fetchedAt := time.Now()
	if r.Cache != nil {
		if r.Cache.SetBlobHosts(meta.BlobHosts, fetchedAt) {
			log.Info("GitHub's published storage accounts changed", "accounts", len(meta.BlobHosts))
		}
		// The held list, not the response's: a save replaces the whole persisted copy.
		meta.BlobHosts = r.Cache.BlobHosts()
		meta.BlobHostsAt, _ = r.Cache.BlobHostsNamedAt()
		// Stamped before Set: until the stamp, a concurrent Seed would replace the ranges.
		r.Cache.MarkRefreshed(fetchedAt)
		r.Cache.Set(cidrs)
	}
	// A failed write costs only the next restart's head start, so it does not fail
	// the refresh.
	if r.Store != nil {
		if err := r.Store.Save(ctx, meta, fetchedAt); err != nil {
			log.Error("failed to persist GitHub IP ranges", "error", err)
		}
	}

	// v2 NetworkPolicy refresh passes are gated on the opt-in
	// actions-gateway.com/v2 CRDs being installed (detected once at startup,
	// see V2Installed). Without them, listing the v2 kinds below would fail
	// with "no matches for kind" on every tick; skipping the passes keeps the loop
	// quiet.
	if !r.V2Enabled {
		return nil
	}

	// Patch every managed EgressProxy NetworkPolicy: its GitHub-CIDR egress
	// allowlist is derived from this cache, so it must be refreshed when GitHub's
	// published ranges rotate. A List failure is logged and skipped rather than
	// returned, so a transient list error does not fail the whole refresh loop.
	var epList gmcv2.EgressProxyList
	if err := r.List(ctx, &epList); err != nil {
		log.Error("failed to list EgressProxies", "error", err)
		return nil
	}
	for i := range epList.Items {
		heartbeat.Stamp(ctx)
		ep := &epList.Items[i]
		if !ep.DeletionTimestamp.IsZero() {
			continue
		}
		if ep.Spec.ManagedNetworkPolicy != nil && !*ep.Spec.ManagedNetworkPolicy {
			continue
		}
		if !egressUsesCIDR(ep.Spec) {
			continue // FQDN mode: no CIDRs here; requeueOnBlobHostChange carries the names
		}
		if err := r.patchEgressProxyNetworkPolicy(ctx, ep, cidrs); err != nil {
			log.Error("failed to patch EgressProxy NetworkPolicy", "namespace", ep.Namespace, "name", ep.Name, "error", err)
		}
	}

	// A v2 gateway with no defaultProxyRef (§H.10) carries this cache's GitHub ranges on
	// its AGC and direct-egress NetworkPolicies, so they are refreshed like the proxy
	// policies above; a proxied gateway's carry none.
	var v2agList gmcv2.ActionsGatewayList
	if err := r.List(ctx, &v2agList); err != nil {
		log.Error("failed to list v2 ActionsGateways", "error", err)
		return nil
	}
	for i := range v2agList.Items {
		heartbeat.Stamp(ctx)
		v2ag := &v2agList.Items[i]
		if !v2ag.DeletionTimestamp.IsZero() {
			continue
		}
		if v2ag.Spec.DefaultProxyRef != nil {
			continue // proxied: its NetworkPolicies carry no GitHub rule
		}
		if err := r.patchDirectEgressNetworkPolicies(ctx, v2ag, cidrs); err != nil {
			log.Error("failed to patch direct-egress NetworkPolicies", "namespace", v2ag.Namespace, "name", v2ag.Name, "error", err)
		}
	}
	return nil
}

// seedWhatIsMissing reads the persisted copy while the cache lacks ranges or storage
// accounts, so a replica whose read on taking the lead failed gets another before each
// fetch attempt.
func (r *IPRangeReconciler) seedWhatIsMissing(ctx context.Context, log *slog.Logger) {
	if r.Store == nil || r.Cache == nil {
		return
	}
	_, ranges := r.Cache.LastRefresh()
	_, hosts := r.Cache.BlobHostsNamedAt()
	if ranges && hosts {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, seedReadTimeout)
	defer cancel()
	if _, err := r.Store.SeedCache(ctx, r.Cache, time.Now()); err != nil {
		log.Warn("not seeding GitHub IP ranges from the persisted copy", "error", err)
	}
}

// patchDirectEgressNetworkPolicies refreshes a direct-egress v2 ActionsGateway's AGC,
// workload and direct-egress NetworkPolicy egress rules from the current CIDR set, so the
// direct-egress GitHub allowlist stays current as GitHub rotates ranges. The
// direct-mode analogue of patchEgressProxyNetworkPolicy. A
// NetworkPolicy that does not exist yet (or is being removed) is skipped; the per-CR
// reconcile creates it. The patch is metrics-counted once per gateway.
func (r *IPRangeReconciler) patchDirectEgressNetworkPolicies(ctx context.Context, ag *gmcv2.ActionsGateway, cidrs []net.IPNet) error {
	patched := false
	patch := func(name string, desired *networkingv1.NetworkPolicy) (found bool, err error) {
		var np networkingv1.NetworkPolicy
		if err := r.Get(ctx, types.NamespacedName{Namespace: ag.Namespace, Name: name}, &np); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		np.Spec.Egress = desired.Spec.Egress
		np.Spec.Ingress = desired.Spec.Ingress
		if err := r.Update(ctx, &np); err != nil {
			return true, err
		}
		patched = true
		return true, nil
	}

	// This patch replaces Egress wholesale, so it must reproduce every rule the
	// per-CR reconcile emits — including the cross-namespace proxy peers (§H.9). A
	// direct-egress gateway can still hold RunnerSets that name a shared proxy, and
	// omitting the peers here would strip their egress on the next IP refresh.
	remoteProxies, err := grantedRemoteProxies(ctx, r.Client, ag)
	if err != nil {
		return err
	}
	workloadNP := buildWorkloadNetworkPolicyV2(ag, remoteProxies)
	directNP := buildDirectEgressNetworkPolicyV2(ag, cidrs)
	agcNP := buildAGCNetworkPolicyV2(ag, r.APIServerCIDRs, cidrs, true, remoteProxies)
	attributes, _, err := attributionEgress(ctx, r.Client, ag.Namespace, remoteProxies, time.Now())
	if err != nil {
		return err
	}
	if attributes {
		applyAttributionEgress(workloadNP, agcNP, remoteProxies)
	}
	directFound, err := patch(directNPNameV2(ag), directNP)
	if err != nil {
		return err
	}
	// A workload policy written by an earlier GMC still carries the GitHub rule; leave it
	// until the per-CR reconcile has created the direct policy that replaces it.
	if directFound {
		if _, err := patch(workloadNPNameV2(ag), workloadNP); err != nil {
			return err
		}
	}
	if _, err := patch(agcNameV2(ag), agcNP); err != nil {
		return err
	}
	if patched && r.Metrics != nil {
		r.Metrics.IPRangeUpdates.WithLabelValues(ag.Namespace).Inc()
	}
	return nil
}

// patchEgressProxyNetworkPolicy refreshes one EgressProxy's proxy NetworkPolicy
// egress/ingress rules from the current CIDR set.
func (r *IPRangeReconciler) patchEgressProxyNetworkPolicy(ctx context.Context, ep *gmcv2.EgressProxy, cidrs []net.IPNet) error {
	var np networkingv1.NetworkPolicy
	if err := r.Get(ctx, types.NamespacedName{Namespace: ep.Namespace, Name: proxyResourceName(ep)}, &np); err != nil {
		return client.IgnoreNotFound(err) // NetworkPolicy may not exist yet or is being removed
	}

	desired := buildEgressProxyNetworkPolicy(ep, cidrs)
	// Ingress is replaced wholesale, so the attributed ports' rules are
	// rebuilt from the port map the pool's Deployment carries.
	var dep appsv1.Deployment
	if err := r.Get(ctx, types.NamespacedName{Namespace: ep.Namespace, Name: proxyResourceName(ep)}, &dep); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	ports, held := splitLiveAttributionPorts(&dep)
	applyAttributionToNetworkPolicy(desired, ep, ports, held)
	np.Spec.Egress = desired.Spec.Egress
	np.Spec.Ingress = desired.Spec.Ingress

	if err := r.Update(ctx, &np); err != nil {
		return err
	}
	if r.Metrics != nil {
		r.Metrics.IPRangeUpdates.WithLabelValues(ep.Namespace).Inc()
	}
	return nil
}
