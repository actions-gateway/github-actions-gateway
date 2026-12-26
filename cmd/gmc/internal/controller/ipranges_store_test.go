package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/actions-gateway/github-actions-gateway/githubapp/httpx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const storeTestNamespace = "gmc-system"

func newTestIPRangeStore(t *testing.T, objs ...client.Object) (*IPRangeStore, client.Client) {
	t.Helper()
	fc := fake.NewClientBuilder().WithScheme(newIPRangeScheme(t)).WithObjects(objs...).Build()
	return &IPRangeStore{Reader: fc, Writer: fc, Namespace: storeTestNamespace, Name: IPRangeStoreName, MaxAge: 49 * time.Hour}, fc
}

func storeConfigMap(data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: storeTestNamespace, Name: IPRangeStoreName},
		Data:       data,
	}
}

func TestIPRangeStore_SaveThenLoad(t *testing.T) {
	ctx := context.Background()
	store, _ := newTestIPRangeStore(t)
	fetchedAt := time.Date(2026, 10, 24, 9, 30, 0, 123, time.UTC)
	cidrs := []net.IPNet{parseCIDR(t, "140.82.112.0/20"), parseCIDR(t, "2a0a:a440::/29")}

	require.NoError(t, store.Save(ctx, GitHubMeta{CIDRs: cidrs}, fetchedAt))
	got, gotAt, err := store.Load(ctx, fetchedAt.Add(time.Hour))
	require.NoError(t, err)
	assert.Equal(t, cidrs, got.CIDRs)
	assert.True(t, gotAt.Equal(fetchedAt), "fetch time must round-trip, got %s", gotAt)

	// A second save overwrites the first rather than failing on AlreadyExists.
	newer := []net.IPNet{parseCIDR(t, "192.30.252.0/22")}
	require.NoError(t, store.Save(ctx, GitHubMeta{CIDRs: newer}, fetchedAt.Add(24*time.Hour)))
	got, _, err = store.Load(ctx, fetchedAt.Add(25*time.Hour))
	require.NoError(t, err)
	assert.Equal(t, newer, got.CIDRs)
}

func TestIPRangeStore_LoadMissingSeedsNothing(t *testing.T) {
	store, _ := newTestIPRangeStore(t)
	got, _, err := store.Load(context.Background(), time.Now())
	require.NoError(t, err)
	assert.Empty(t, got)
}

// TestIPRangeStore_LoadFailsClosed pins that every reason to distrust a persisted
// copy yields no CIDRs at all, never the parseable subset: a seeded set must not
// be wider than, or older than, what the running GMC would itself still serve.
func TestIPRangeStore_LoadFailsClosed(t *testing.T) {
	now := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)
	stamp := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339Nano) }
	cases := map[string]map[string]string{
		"corrupt entry beside good ones": {"cidrs": "140.82.112.0/20\n0.0.0.0/0x\n192.30.252.0/22", "fetchedAt": stamp(-time.Hour)},
		"bare address, not a CIDR":       {"cidrs": "140.82.112.1", "fetchedAt": stamp(-time.Hour)},
		"empty set":                      {"cidrs": "", "fetchedAt": stamp(-time.Hour)},
		"no fetch time":                  {"cidrs": "140.82.112.0/20"},
		"unparseable fetch time":         {"cidrs": "140.82.112.0/20", "fetchedAt": "yesterday"},
		"fetch time in the future":       {"cidrs": "140.82.112.0/20", "fetchedAt": stamp(time.Minute)},
		"older than the maximum age":     {"cidrs": "140.82.112.0/20", "fetchedAt": stamp(-49*time.Hour - time.Second)},
		"exactly the maximum age":        {"cidrs": "140.82.112.0/20", "fetchedAt": stamp(-49 * time.Hour)},
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			store, _ := newTestIPRangeStore(t, storeConfigMap(data))
			got, _, err := store.Load(context.Background(), now)
			require.Error(t, err)
			assert.Empty(t, got)

			cache := &IPRangeCache{}
			n, err := store.SeedCache(context.Background(), cache, now)
			require.Error(t, err)
			assert.Zero(t, n)
			assert.Empty(t, cache.Snapshot())
			_, refreshed := cache.LastRefresh()
			assert.False(t, refreshed)
		})
	}

	t.Run("no maximum age configured", func(t *testing.T) {
		store, _ := newTestIPRangeStore(t, storeConfigMap(map[string]string{"cidrs": "140.82.112.0/20", "fetchedAt": stamp(-time.Minute)}))
		store.MaxAge = 0
		got, _, err := store.Load(context.Background(), now)
		require.Error(t, err)
		assert.Empty(t, got)
	})
}

// A hand-written copy ending in a newline is read, not refused as an empty entry.
func TestIPRangeStore_LoadToleratesTrailingNewline(t *testing.T) {
	now := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)
	store, _ := newTestIPRangeStore(t, storeConfigMap(map[string]string{
		"cidrs": "140.82.112.0/20\n192.30.252.0/22\n", "fetchedAt": now.Add(-time.Hour).Format(time.RFC3339Nano),
	}))
	got, _, err := store.Load(context.Background(), now)
	require.NoError(t, err)
	assert.Equal(t, []net.IPNet{parseCIDR(t, "140.82.112.0/20"), parseCIDR(t, "192.30.252.0/22")}, got.CIDRs)
}

func TestIPRangeStore_SeedCacheServesUntilExpiry(t *testing.T) {
	fetchedAt := time.Date(2026, 10, 24, 0, 0, 0, 0, time.UTC)
	store, _ := newTestIPRangeStore(t, storeConfigMap(map[string]string{
		"cidrs": "140.82.112.0/20", "fetchedAt": fetchedAt.Format(time.RFC3339Nano),
	}))
	clock := fetchedAt.Add(48 * time.Hour)
	cache := &IPRangeCache{now: func() time.Time { return clock }}

	n, err := store.SeedCache(context.Background(), cache, clock)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, []net.IPNet{parseCIDR(t, "140.82.112.0/20")}, cache.Snapshot())
	last, ok := cache.LastRefresh()
	require.True(t, ok)
	assert.True(t, last.Equal(fetchedAt), "seeded cache must report the persisted fetch time, got %s", last)

	// At fetchedAt+MaxAge the seed is no longer served, though no fetch has landed.
	clock = fetchedAt.Add(store.MaxAge)
	assert.Empty(t, cache.Snapshot())
}

func TestIPRangeCache_FetchReplacesSeed(t *testing.T) {
	fetchedAt := time.Date(2026, 10, 24, 0, 0, 0, 0, time.UTC)
	clock := fetchedAt
	cache := &IPRangeCache{now: func() time.Time { return clock }}
	require.True(t, cache.Seed([]net.IPNet{parseCIDR(t, "140.82.112.0/20")}, fetchedAt, fetchedAt.Add(time.Hour)))

	fresh := []net.IPNet{parseCIDR(t, "192.30.252.0/22")}
	cache.Set(fresh)
	cache.MarkRefreshed(fetchedAt.Add(time.Minute))

	// A fetched set carries no expiry: it is served past the seed's.
	clock = fetchedAt.Add(2 * time.Hour)
	assert.Equal(t, fresh, cache.Snapshot())
}

func TestIPRangeCache_SeedNeverOverwritesAFetch(t *testing.T) {
	cache := &IPRangeCache{}
	fresh := []net.IPNet{parseCIDR(t, "192.30.252.0/22")}
	cache.Set(fresh)
	cache.MarkRefreshed(time.Now())

	assert.False(t, cache.Seed([]net.IPNet{parseCIDR(t, "140.82.112.0/20")}, time.Now().Add(-time.Hour), time.Now().Add(time.Hour)))
	assert.Equal(t, fresh, cache.Snapshot())
}

func TestIPRangeReconciler_PersistsSuccessfulFetch(t *testing.T) {
	ctx := context.Background()
	store, fc := newTestIPRangeStore(t)
	cidrs := []net.IPNet{parseCIDR(t, "140.82.112.0/20")}
	r := &IPRangeReconciler{Client: fc, Fetcher: &stubFetcher{cidrs: cidrs}, Cache: &IPRangeCache{}, Store: store}

	before := time.Now()
	require.NoError(t, r.reconcileAll(ctx, slog.Default()))
	got, fetchedAt, err := store.Load(ctx, time.Now())
	require.NoError(t, err)
	assert.Equal(t, cidrs, got.CIDRs)
	assert.False(t, fetchedAt.Before(before))
}

func TestIPRangeReconciler_FailedFetchLeavesStoreAlone(t *testing.T) {
	ctx := context.Background()
	stamp := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
	store, fc := newTestIPRangeStore(t, storeConfigMap(map[string]string{"cidrs": "140.82.112.0/20", "fetchedAt": stamp}))
	r := &IPRangeReconciler{Client: fc, Fetcher: &stubFetcher{err: errors.New("network error")}, Cache: &IPRangeCache{}, Store: store}

	require.Error(t, r.reconcileAll(ctx, slog.Default()))
	var cm corev1.ConfigMap
	require.NoError(t, fc.Get(ctx, client.ObjectKey{Namespace: storeTestNamespace, Name: IPRangeStoreName}, &cm))
	assert.Equal(t, stamp, cm.Data["fetchedAt"])
}

// The owner reference is what lets helm uninstall remove the ConfigMap with the
// GMC's Deployment; one written by a build without it gains it on the next save.
func TestIPRangeStore_SaveWritesOwner(t *testing.T) {
	ctx := context.Background()
	owner := metav1.OwnerReference{APIVersion: "apps/v1", Kind: "Deployment", Name: "gmc", UID: "d-uid"}
	cidrs := []net.IPNet{parseCIDR(t, "140.82.112.0/20")}
	read := func(t *testing.T, fc client.Client) []metav1.OwnerReference {
		t.Helper()
		var cm corev1.ConfigMap
		require.NoError(t, fc.Get(ctx, client.ObjectKey{Namespace: storeTestNamespace, Name: IPRangeStoreName}, &cm))
		return cm.OwnerReferences
	}

	t.Run("on create", func(t *testing.T) {
		store, fc := newTestIPRangeStore(t)
		store.Owner = &owner
		require.NoError(t, store.Save(ctx, GitHubMeta{CIDRs: cidrs}, time.Now()))
		assert.Equal(t, []metav1.OwnerReference{owner}, read(t, fc))
	})
	t.Run("added on update, never duplicated", func(t *testing.T) {
		store, fc := newTestIPRangeStore(t, storeConfigMap(nil))
		store.Owner = &owner
		require.NoError(t, store.Save(ctx, GitHubMeta{CIDRs: cidrs}, time.Now()))
		require.NoError(t, store.Save(ctx, GitHubMeta{CIDRs: cidrs}, time.Now()))
		assert.Equal(t, []metav1.OwnerReference{owner}, read(t, fc))
	})
	t.Run("none without an owner", func(t *testing.T) {
		store, fc := newTestIPRangeStore(t)
		require.NoError(t, store.Save(ctx, GitHubMeta{CIDRs: cidrs}, time.Now()))
		assert.Empty(t, read(t, fc))
	})
}

// A GMC that seeds from a copy and never completes a fetch (a spent /meta quota)
// still owns it, because Save is the only other place the owner is written.
func TestIPRangeStore_AdoptOwner(t *testing.T) {
	ctx := context.Background()
	owner := metav1.OwnerReference{APIVersion: "apps/v1", Kind: "Deployment", Name: "gmc", UID: "d-uid"}
	other := metav1.OwnerReference{APIVersion: "apps/v1", Kind: "Deployment", Name: "old", UID: "o-uid"}
	seed := map[string]string{"cidrs": "140.82.112.0/20", "fetchedAt": time.Now().UTC().Format(time.RFC3339Nano)}
	read := func(t *testing.T, fc client.Client) corev1.ConfigMap {
		t.Helper()
		var cm corev1.ConfigMap
		require.NoError(t, fc.Get(ctx, client.ObjectKey{Namespace: storeTestNamespace, Name: IPRangeStoreName}, &cm))
		return cm
	}

	t.Run("adds the owner to a copy without one and keeps its data", func(t *testing.T) {
		store, fc := newTestIPRangeStore(t, storeConfigMap(seed))
		store.Owner = &owner
		require.NoError(t, store.AdoptOwner(ctx))
		cm := read(t, fc)
		assert.Equal(t, []metav1.OwnerReference{owner}, cm.OwnerReferences)
		assert.Equal(t, seed, cm.Data)
	})
	t.Run("keeps another owner and never duplicates its own", func(t *testing.T) {
		cm := storeConfigMap(seed)
		cm.OwnerReferences = []metav1.OwnerReference{other}
		store, fc := newTestIPRangeStore(t, cm)
		store.Owner = &owner
		require.NoError(t, store.AdoptOwner(ctx))
		require.NoError(t, store.AdoptOwner(ctx))
		assert.Equal(t, []metav1.OwnerReference{other, owner}, read(t, fc).OwnerReferences)
	})
	t.Run("a copy already owned is not rewritten", func(t *testing.T) {
		cm := storeConfigMap(seed)
		cm.OwnerReferences = []metav1.OwnerReference{owner}
		store, fc := newTestIPRangeStore(t, cm)
		store.Owner = &owner
		before := read(t, fc).ResourceVersion
		require.NoError(t, store.AdoptOwner(ctx))
		assert.Equal(t, before, read(t, fc).ResourceVersion)
	})
	t.Run("a conflicting write is re-read and retried", func(t *testing.T) {
		conflicts := 1
		fc := fake.NewClientBuilder().WithScheme(newIPRangeScheme(t)).WithObjects(storeConfigMap(seed)).
			WithInterceptorFuncs(interceptor.Funcs{Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if conflicts > 0 {
					conflicts--
					return apierrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, obj.GetName(), errors.New("stale"))
				}
				return c.Update(ctx, obj, opts...)
			}}).Build()
		store := &IPRangeStore{Reader: fc, Writer: fc, Namespace: storeTestNamespace, Name: IPRangeStoreName, MaxAge: 49 * time.Hour, Owner: &owner}
		require.NoError(t, store.AdoptOwner(ctx))
		assert.Zero(t, conflicts, "the conflict was never injected")
		assert.Equal(t, []metav1.OwnerReference{owner}, read(t, fc).OwnerReferences)
	})
	t.Run("no copy creates none", func(t *testing.T) {
		store, fc := newTestIPRangeStore(t)
		store.Owner = &owner
		require.NoError(t, store.AdoptOwner(ctx))
		var cm corev1.ConfigMap
		err := fc.Get(ctx, client.ObjectKey{Namespace: storeTestNamespace, Name: IPRangeStoreName}, &cm)
		assert.True(t, apierrors.IsNotFound(err), "got %v", err)
	})
	t.Run("no owner configured leaves the copy alone", func(t *testing.T) {
		store, fc := newTestIPRangeStore(t, storeConfigMap(seed))
		require.NoError(t, store.AdoptOwner(ctx))
		assert.Empty(t, read(t, fc).OwnerReferences)
	})
}

// An empty /meta response is a failed fetch: it keeps the seed rather than blanking
// the cache behind a fresh refresh stamp.
func TestIPRangeReconciler_EmptyFetchKeepsSeed(t *testing.T) {
	ctx := context.Background()
	store, fc := newTestIPRangeStore(t)
	seeded := []net.IPNet{parseCIDR(t, "140.82.112.0/20")}
	fetchedAt := time.Now().Add(-time.Hour)
	cache := &IPRangeCache{}
	require.True(t, cache.Seed(seeded, fetchedAt, fetchedAt.Add(store.MaxAge)))
	r := &IPRangeReconciler{Client: fc, Fetcher: &stubFetcher{}, Cache: cache, Store: store}

	require.Error(t, r.reconcileAll(ctx, slog.Default()))
	assert.Equal(t, seeded, cache.Snapshot())
	last, _ := cache.LastRefresh()
	assert.True(t, last.Equal(fetchedAt), "an empty fetch must not stamp a refresh")
	got, _, err := store.Load(ctx, time.Now())
	require.NoError(t, err)
	assert.Empty(t, got, "an empty fetch writes nothing to the store")
}

// The e2e suite seeds the store with ConfigMap data built by IPRangeStoreData
// from a /meta body fetched by the CI job's own token. That data must
// load exactly as a Save'd copy does, or the GMC would start with no ranges.
func TestIPRangeStore_SeededFromMetaBodyLoads(t *testing.T) {
	body := `{"api":["192.30.252.0/22"],"actions":["4.148.0.0/16"],"web":["140.82.112.0/20","not-a-cidr"],"domains":{"actions":["github.com","productionresultssa0.blob.core.windows.net"]}}`
	meta, err := ParseGitHubMeta(strings.NewReader(body))
	require.NoError(t, err)
	require.Len(t, meta.CIDRs, 3, "the malformed entry is skipped")

	fetchedAt := time.Now().Add(-time.Minute)
	store, _ := newTestIPRangeStore(t, storeConfigMap(IPRangeStoreData(meta, fetchedAt)))
	cache := &IPRangeCache{}
	n, err := store.SeedCache(context.Background(), cache, time.Now())
	require.NoError(t, err)
	assert.Equal(t, 3, n)
	assert.Equal(t, meta.CIDRs, cache.Snapshot())
	assert.Equal(t, []string{"productionresultssa0.blob.core.windows.net"}, cache.BlobHosts())
}

// A GMC whose own /meta fetch is rate limited keeps serving the seeded set for as
// long as the limit lasts, which is what leaves the proxy NetworkPolicy a 443 rule
// in e2e when the runner address's quota is spent. Every wait is a
// rate-limit wait here, so the cache is read after more than one failed fetch.
func TestIPRangeReconciler_RateLimitedFetchKeepsSeed(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store, fc := newTestIPRangeStore(t)
	seeded := []net.IPNet{parseCIDR(t, "140.82.112.0/20")}
	fetchedAt := time.Now().Add(-time.Minute)
	require.NoError(t, store.Save(ctx, GitHubMeta{CIDRs: seeded}, fetchedAt))
	cache := &IPRangeCache{}
	n, err := store.SeedCache(ctx, cache, time.Now())
	require.NoError(t, err)
	require.Equal(t, 1, n)

	limited := fmt.Errorf("GitHub meta returned 403: %w", &httpx.RateLimitError{RetryAfter: 28 * time.Minute})
	ff := &scriptedFetcher{errs: []error{limited, limited, limited}}
	waits := 0
	r := &IPRangeReconciler{
		Client:  fc,
		Fetcher: ff,
		Cache:   cache,
		Store:   store,
		after: func(time.Duration) <-chan time.Time {
			waits++
			if waits == 2 {
				cancel()
			}
			ch := make(chan time.Time, 1)
			ch <- time.Time{}
			return ch
		},
	}

	r.reconcileInitial(ctx, slog.Default())

	require.GreaterOrEqual(t, waits, 2, "the fetch must have been refused more than once")
	assert.Equal(t, seeded, cache.Snapshot())
	last, _ := cache.LastRefresh()
	assert.True(t, last.Equal(fetchedAt), "a refused fetch must not stamp a refresh")
}
