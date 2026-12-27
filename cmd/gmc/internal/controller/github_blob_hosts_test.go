package controller

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	gmcv2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const (
	blobHostA = "productionresultssa0.blob.core.windows.net"
	blobHostB = "productionresultssa1.blob.core.windows.net"
	blobHostC = "productionresultssa2.blob.core.windows.net"
)

func TestParseGitHubBlobEgress(t *testing.T) {
	for in, want := range map[string]GitHubBlobEgress{
		"":          GitHubBlobEgressPublished,
		"Published": GitHubBlobEgressPublished,
		"Wildcard":  GitHubBlobEgressWildcard,
	} {
		got, err := ParseGitHubBlobEgress(in)
		require.NoError(t, err, "%q", in)
		assert.Equal(t, want, got, "%q", in)
	}
	for _, in := range []string{"wildcard", "none", "*"} {
		_, err := ParseGitHubBlobEgress(in)
		assert.ErrorContains(t, err, "--github-blob-egress", "%q", in)
	}
}

func TestParseGitHubBlobHosts(t *testing.T) {
	got, err := ParseGitHubBlobHosts(" " + blobHostB + ", ," + blobHostA)
	require.NoError(t, err)
	assert.Equal(t, []string{blobHostB, blobHostA}, got)

	got, err = ParseGitHubBlobHosts("")
	require.NoError(t, err)
	assert.Empty(t, got)

	for _, in := range []string{
		"*.blob.core.windows.net", "blob.core.windows.net", ".blob.core.windows.net",
		"*", "a*c.blob.core.windows.net", "x.acct.blob.core.windows.net",
		"acct.file.core.windows.net", "acct.blob.core.windows.net.evil.example",
		"acct.blob.core.windows.net:443", "ab.blob.core.windows.net", "Acct.blob.core.windows.net", "acct.blob.core.windows.net.",
		blobHostA + ",*.blob.core.windows.net", blobHostA + "\n*.blob.core.windows.net",
	} {
		_, err := ParseGitHubBlobHosts(in)
		assert.ErrorContains(t, err, "--additional-github-blob-hosts", "%q must not widen the list", in)
	}
}

func TestParseGitHubMeta_BlobHosts(t *testing.T) {
	for _, tc := range []struct {
		name, domains string
		want          []string
	}{
		{"sorted, deduplicated, accounts only",
			`{"website":["*.github.com"],"actions":["github.com","` + blobHostB + `","*.actions.githubusercontent.com","` + blobHostA + `","` + blobHostB + `"]}`,
			[]string{blobHostA, blobHostB}},
		{"a published wildcard is not taken", `{"actions":["*.blob.core.windows.net","` + blobHostA + `"]}`, []string{blobHostA}},
		{"empty", `{"actions":[]}`, nil},
		{"key missing", `{"website":["github.com"]}`, nil},
		{"null", `null`, nil},
		{"key became an object", `{"actions":{"full_domains":["` + blobHostA + `"]}}`, nil},
		{"domains became a list", `["` + blobHostA + `"]`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"actions":["4.148.0.0/16"],"domains":` + tc.domains + `}`
			require.True(t, json.Valid([]byte(body)))
			got, err := ParseGitHubMeta(strings.NewReader(body))
			require.NoError(t, err, "no shape of domains may fail the CIDR refresh")
			assert.Len(t, got.CIDRs, 1)
			assert.ElementsMatch(t, tc.want, got.BlobHosts)
			assert.True(t, slices.IsSorted(got.BlobHosts))
		})
	}
	t.Run("no domains at all", func(t *testing.T) {
		got, err := ParseGitHubMeta(strings.NewReader(`{"actions":["4.148.0.0/16"]}`))
		require.NoError(t, err)
		assert.Len(t, got.CIDRs, 1)
		assert.Empty(t, got.BlobHosts)
	})
}

// reconcileHostnameLayers reconciles an FQDN-mode pool with a CONNECT allowlist and
// returns the hostnames each layer admits, wildcards reduced to their parent domain as
// the proxy's suffix matcher takes them.
func reconcileHostnameLayers(t *testing.T, backend FQDNBackend, configure func(*EgressProxyReconciler)) (policy, connect []string) {
	t.Helper()
	scheme := egressProxyTestScheme(t)
	ep := newEP("shared", "team-a", func(ep *gmcv2.EgressProxy) {
		ep.Spec.EgressPolicyMode = gmcv2.EgressPolicyModeFQDN
		ep.Spec.DestinationFQDNs = []string{"proxy.golang.org"}
	})
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ep).WithStatusSubresource(ep).Build()
	r := &EgressProxyReconciler{Client: c, Scheme: scheme, IPCache: &IPRangeCache{}, ProxyImage: "proxy:test", FQDNBackend: backend}
	configure(r)
	ctx := context.Background()
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ep)})
	require.NoError(t, err)

	gvk := map[FQDNBackend]schema.GroupVersionKind{
		FQDNBackendCilium: ciliumNetworkPolicyGVK,
		FQDNBackendCalico: calicoNetworkPolicyGVK,
		FQDNBackendGKE:    gkeFQDNNetworkPolicyGVK,
	}[backend]
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: "shared-proxy-fqdn"}, u))
	egress, _, err := unstructured.NestedSlice(u.Object, "spec", "egress")
	require.NoError(t, err)
	rule := egress[len(egress)-1].(map[string]interface{})
	if domains, ok, _ := unstructured.NestedStringSlice(rule, "destination", "domains"); ok {
		policy = domains
	}
	for _, key := range []string{"toFQDNs", "matches"} {
		entries, _, _ := unstructured.NestedSlice(rule, key)
		for _, e := range entries {
			for _, v := range e.(map[string]interface{}) {
				policy = append(policy, v.(string))
			}
		}
	}
	for i := range policy {
		policy[i] = proxyHostSuffix(policy[i])
	}

	var dep appsv1.Deployment
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: "shared-proxy"}, &dep))
	for _, e := range dep.Spec.Template.Spec.Containers[0].Env {
		if e.Name == "PROXY_ALLOWED_HOST_SUFFIXES" {
			connect = strings.Split(e.Value, ",")
		}
	}
	return policy, connect
}

func TestEgressProxyReconcile_BlobHostsReachBothLayers(t *testing.T) {
	const wildcardSuffix = "blob.core.windows.net"
	for _, backend := range []FQDNBackend{FQDNBackendCilium, FQDNBackendCalico, FQDNBackendGKE} {
		for _, tc := range []struct {
			name      string
			configure func(*EgressProxyReconciler)
			want      []string
		}{
			{"published by default", func(r *EgressProxyReconciler) {
				r.IPCache.SetBlobHosts([]string{blobHostB, blobHostA}, time.Now())
			}, []string{blobHostA, blobHostB}},
			{"additional hosts join the published list", func(r *EgressProxyReconciler) {
				r.IPCache.SetBlobHosts([]string{blobHostA, blobHostB}, time.Now())
				r.AdditionalGitHubBlobHosts = []string{blobHostC, blobHostB}
			}, []string{blobHostA, blobHostB, blobHostC}},
			{"no list loaded admits none", func(*EgressProxyReconciler) {}, nil},
			{"no cache admits only the additional hosts", func(r *EgressProxyReconciler) {
				r.IPCache = nil
				r.AdditionalGitHubBlobHosts = []string{blobHostC}
			}, []string{blobHostC}},
			{"wildcard is explicit", func(r *EgressProxyReconciler) {
				r.IPCache.SetBlobHosts([]string{blobHostA}, time.Now())
				r.GitHubBlobEgress = GitHubBlobEgressWildcard
			}, []string{wildcardSuffix}},
		} {
			t.Run(string(backend)+"/"+tc.name, func(t *testing.T) {
				policy, connect := reconcileHostnameLayers(t, backend, tc.configure)
				assert.Contains(t, policy, "api.github.com")
				assert.ElementsMatch(t, policy, connect, "the FQDN policy and the CONNECT allowlist must admit the same hosts")
				got := slices.DeleteFunc(slices.Clone(policy), func(h string) bool { return !strings.HasSuffix(h, wildcardSuffix) })
				assert.ElementsMatch(t, tc.want, got)
			})
		}
	}
}

// The CONNECT allowlist is the only hostname layer a CIDR-mode pool has, and it takes
// the published list too.
func TestEgressProxyReconcile_CIDRModeConnectAllowlistIsNarrowed(t *testing.T) {
	scheme := egressProxyTestScheme(t)
	ep := newEP("shared", "team-a", func(ep *gmcv2.EgressProxy) {
		ep.Spec.DestinationCIDRs = []string{"10.0.0.0/8"}
	})
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ep).WithStatusSubresource(ep).Build()
	cache := &IPRangeCache{}
	cache.SetBlobHosts([]string{blobHostA}, time.Now())
	r := &EgressProxyReconciler{Client: c, Scheme: scheme, IPCache: cache, ProxyImage: "proxy:test"}
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ep)})
	require.NoError(t, err)

	var dep appsv1.Deployment
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "team-a", Name: "shared-proxy"}, &dep))
	var suffixes []string
	for _, e := range dep.Spec.Template.Spec.Containers[0].Env {
		if e.Name == "PROXY_ALLOWED_HOST_SUFFIXES" {
			suffixes = strings.Split(e.Value, ",")
		}
	}
	assert.Contains(t, suffixes, blobHostA)
	assert.NotContains(t, suffixes, "blob.core.windows.net")
}

// metaFetcher returns each of metas in turn, then the last one again.
type metaFetcher struct{ metas []GitHubMeta }

func (f *metaFetcher) FetchIPRanges(context.Context) (GitHubMeta, error) {
	m := f.metas[0]
	if len(f.metas) > 1 {
		f.metas = f.metas[1:]
	}
	return m, nil
}

// A response that names no storage account keeps the last known list in force, in the
// persisted copy, and across a restart that reads it.
func TestIPRangeReconciler_MissingBlobHostsKeepLastKnown(t *testing.T) {
	ctx := context.Background()
	cidrs := []net.IPNet{parseCIDR(t, "140.82.112.0/20")}
	store, fc := newTestIPRangeStore(t)
	cache := &IPRangeCache{}
	r := &IPRangeReconciler{Client: fc, Cache: cache, Store: store, Fetcher: &metaFetcher{metas: []GitHubMeta{
		{CIDRs: cidrs, BlobHosts: []string{blobHostA, blobHostB}},
		{CIDRs: cidrs},
		{CIDRs: cidrs, BlobHosts: []string{}},
		{CIDRs: cidrs, BlobHosts: []string{blobHostC}},
	}}}

	want := []string{blobHostA, blobHostB}
	for _, step := range []string{"named", "key missing", "key empty"} {
		require.NoError(t, r.reconcileAll(ctx, slog.Default()), step)
		assert.Equal(t, want, cache.BlobHosts(), step)

		restarted := &IPRangeCache{}
		_, err := store.SeedCache(ctx, restarted, time.Now())
		require.NoError(t, err, step)
		assert.Equal(t, want, restarted.BlobHosts(), "after a restart: %s", step)

		policy, _ := reconcileHostnameLayers(t, FQDNBackendCilium, func(er *EgressProxyReconciler) { er.IPCache = restarted })
		assert.Subset(t, policy, want, step)
		assert.NotContains(t, policy, "blob.core.windows.net", "%s must never fall back to the wildcard", step)
	}

	require.NoError(t, r.reconcileAll(ctx, slog.Default()))
	assert.Equal(t, []string{blobHostC}, cache.BlobHosts(), "a list that names accounts replaces the last one, dropped accounts included")
}

func TestIPRangeStore_BlobHosts(t *testing.T) {
	now := time.Now()
	data := func(hosts string) map[string]string {
		at := now.Add(-time.Hour).UTC().Format(time.RFC3339Nano)
		return map[string]string{"cidrs": "140.82.112.0/20", "fetchedAt": at, "blobHosts": hosts, "blobHostsFetchedAt": at}
	}
	t.Run("a copy from a GMC that wrote none still seeds its ranges", func(t *testing.T) {
		old := data("")
		delete(old, "blobHosts")
		store, _ := newTestIPRangeStore(t, storeConfigMap(old))
		cache := &IPRangeCache{}
		n, err := store.SeedCache(context.Background(), cache, now)
		require.NoError(t, err)
		assert.Equal(t, 1, n)
		assert.Empty(t, cache.BlobHosts())
	})
	for _, bad := range []string{"*.blob.core.windows.net", blobHostA + "\nexfil.example.net"} {
		t.Run("refuses "+bad, func(t *testing.T) {
			store, _ := newTestIPRangeStore(t, storeConfigMap(data(bad)))
			cache := &IPRangeCache{}
			_, err := store.SeedCache(context.Background(), cache, now)
			require.ErrorContains(t, err, "not a storage account hostname")
			assert.Empty(t, cache.BlobHosts())
			assert.Empty(t, cache.Snapshot(), "one bad entry distrusts the whole copy")
		})
	}
}

// Storage accounts load from a copy whose ranges are too old to serve, as a running GMC
// keeps them; only a copy that cannot be trusted yields none.
func TestIPRangeStore_BlobHostsLoadPastMaxAge(t *testing.T) {
	now := time.Now()
	stamp := func(age time.Duration) string { return now.Add(-age).UTC().Format(time.RFC3339Nano) }
	for _, tc := range []struct {
		name, namedAt string
		want          []string
	}{
		{"past the ranges' limit", stamp(50 * time.Hour), []string{blobHostA}},
		{"stamped in the future", stamp(-time.Hour), nil},
		{"no stamp", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, _ := newTestIPRangeStore(t, storeConfigMap(map[string]string{
				"cidrs": "140.82.112.0/20", "fetchedAt": stamp(50 * time.Hour), "blobHosts": blobHostA, "blobHostsFetchedAt": tc.namedAt,
			}))
			cache := &IPRangeCache{}
			_, err := store.SeedCache(context.Background(), cache, now)
			require.Error(t, err)
			assert.Empty(t, cache.Snapshot(), "the ranges are refused either way")
			assert.ElementsMatch(t, tc.want, cache.BlobHosts())
		})
	}
}

// startLead runs what an EgressProxy controller runs when its replica takes the lead.
func startLead(t *testing.T, store *IPRangeStore, cache *IPRangeCache) {
	t.Helper()
	require.NoError(t, store.SeedOnStart(cache).Start(context.Background(), nil))
}

// Without a store, a failover would drop the storage accounts and nothing would say so.
func TestEgressProxyReconciler_SetupRefusesACacheWithoutAStore(t *testing.T) {
	err := (&EgressProxyReconciler{IPCache: &IPRangeCache{}}).SetupWithManager(nil)
	require.ErrorContains(t, err, "without an IPStore")
}

// A standby that started before the first save holds nothing. On taking the lead it
// must program pools from what the old leader saved, not from its own empty cache.
func TestIPRangeStore_StandbyTakesOverWithTheSavedSet(t *testing.T) {
	ctx := context.Background()
	cidrs := []net.IPNet{parseCIDR(t, "140.82.112.0/20")}
	store, fc := newTestIPRangeStore(t)
	leader, standby := &IPRangeCache{}, &IPRangeCache{}
	for _, c := range []*IPRangeCache{leader, standby} {
		_, err := store.SeedCache(ctx, c, time.Now())
		require.NoError(t, err)
	}
	r := &IPRangeReconciler{Client: fc, Cache: leader, Store: store, Fetcher: &metaFetcher{metas: []GitHubMeta{
		{CIDRs: cidrs, BlobHosts: []string{blobHostA, blobHostB}},
	}}}
	require.NoError(t, r.reconcileAll(ctx, slog.Default()))
	require.Empty(t, standby.BlobHosts(), "the standby must start with nothing, or this proves nothing")

	startLead(t, store, standby)
	assert.Equal(t, []string{blobHostA, blobHostB}, standby.BlobHosts())
	assert.Equal(t, cidrs, standby.Snapshot())
	policy, connect := reconcileHostnameLayers(t, FQDNBackendGKE, func(er *EgressProxyReconciler) { er.IPCache = standby })
	assert.Subset(t, policy, []string{blobHostA, blobHostB})
	assert.Subset(t, connect, []string{blobHostA, blobHostB})
}

// A new leader whose own response names no accounts must not save its empty or older
// list over the one the last leader saved.
func TestIPRangeReconciler_NewLeaderKeepsTheSavedBlobHosts(t *testing.T) {
	ctx := context.Background()
	cidrs := []net.IPNet{parseCIDR(t, "140.82.112.0/20")}
	for _, tc := range []struct {
		name string
		held []string
	}{
		{"holding none", nil},
		{"holding an older list", []string{blobHostC}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, fc := newTestIPRangeStore(t)
			named := time.Now().Add(-time.Hour)
			require.NoError(t, store.Save(ctx, GitHubMeta{CIDRs: cidrs, BlobHosts: []string{blobHostA}}, named))
			cache := &IPRangeCache{}
			cache.SetBlobHosts(tc.held, named.Add(-time.Hour))
			cache.MarkRefreshed(named.Add(-time.Hour))

			r := &IPRangeReconciler{Client: fc, Cache: cache, Store: store, Fetcher: &metaFetcher{metas: []GitHubMeta{{CIDRs: cidrs}}}}
			require.NoError(t, r.reconcileAll(ctx, slog.Default()))

			got, fetchedAt, err := store.Load(ctx, time.Now())
			require.NoError(t, err)
			assert.Equal(t, []string{blobHostA}, got.BlobHosts)
			assert.True(t, got.BlobHostsAt.Equal(named), "the accounts keep the time GitHub named them, got %s", got.BlobHostsAt)
			assert.True(t, fetchedAt.After(named), "the ranges take the new fetch's time")

			startLead(t, store, cache)
			assert.Equal(t, []string{blobHostA}, cache.BlobHosts())
		})
	}
}

// A read that fails as the replica takes the lead is tried again with each fetch.
func TestIPRangeReconciler_RetriesAFailedSeed(t *testing.T) {
	ctx := context.Background()
	cidrs := []net.IPNet{parseCIDR(t, "140.82.112.0/20")}
	store, fc := newTestIPRangeStore(t)
	require.NoError(t, store.Save(ctx, GitHubMeta{CIDRs: cidrs, BlobHosts: []string{blobHostA}}, time.Now().Add(-time.Hour)))
	broken := *store
	broken.Reader = interceptor.NewClient(fc.(client.WithWatch), interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return errors.New("apiserver unavailable")
		},
	})
	cache := &IPRangeCache{}
	startLead(t, &broken, cache)
	require.Empty(t, cache.BlobHosts())

	r := &IPRangeReconciler{Client: fc, Cache: cache, Store: store, Fetcher: &stubFetcher{err: errors.New("network error")}}
	require.Error(t, r.reconcileAll(ctx, slog.Default()))
	assert.Equal(t, []string{blobHostA}, cache.BlobHosts())
	assert.Equal(t, cidrs, cache.Snapshot())
}

func TestIPRangeCache_BlobHostsOutliveSeedExpiry(t *testing.T) {
	now := time.Now()
	cache := &IPRangeCache{now: func() time.Time { return now }}
	require.True(t, cache.Seed([]net.IPNet{parseCIDR(t, "140.82.112.0/20")}, now.Add(-time.Hour), now.Add(time.Hour)))
	cache.SetBlobHosts([]string{blobHostA}, time.Now())
	now = now.Add(2 * time.Hour)
	require.Empty(t, cache.Snapshot(), "the seed has expired")
	assert.Equal(t, []string{blobHostA}, cache.BlobHosts())
}

func TestIPRangeCache_BlobHostsChanged(t *testing.T) {
	closed := func(ch <-chan struct{}) bool {
		select {
		case <-ch:
			return true
		default:
			return false
		}
	}
	cache := &IPRangeCache{}
	first := cache.BlobHostsChanged()
	assert.True(t, cache.SetBlobHosts([]string{blobHostB, blobHostA}, time.Now()))
	assert.True(t, closed(first))

	second := cache.BlobHostsChanged()
	assert.False(t, cache.SetBlobHosts([]string{blobHostA, blobHostB, blobHostA}, time.Now()), "the same accounts in another order are not a change")
	assert.False(t, cache.SetBlobHosts(nil, time.Now()), "an empty list is not a change")
	assert.False(t, cache.SetBlobHosts([]string{blobHostC}, time.Now().Add(-time.Hour)), "an older list is not a change")
	assert.False(t, closed(second))

	later := time.Now().Add(time.Hour)
	assert.False(t, cache.SetBlobHosts([]string{blobHostA, blobHostB}, later))
	namedAt, _ := cache.BlobHostsNamedAt()
	assert.True(t, namedAt.Equal(later), "an unchanged list is still a refresh")
	assert.True(t, cache.SetBlobHosts([]string{blobHostA}, later))
	assert.True(t, closed(second))
}
