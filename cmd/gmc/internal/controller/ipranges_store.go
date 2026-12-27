package controller

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;create;update

// IPRangeStoreName is the ConfigMap, in the GMC's own namespace, holding the last
// successfully fetched GitHub IP-range set.
const IPRangeStoreName = "actions-gateway-gmc-ip-ranges"

// ConfigMap data keys of the persisted set: newline-separated CIDRs and storage
// account hostnames, each with the RFC 3339 time of the fetch that returned it. The
// hostnames can be older: a fetch that names none re-saves the last known list.
const (
	ipRangeStoreCIDRsKey              = "cidrs"
	ipRangeStoreFetchedAtKey          = "fetchedAt"
	ipRangeStoreBlobHostsKey          = "blobHosts"
	ipRangeStoreBlobHostsFetchedAtKey = "blobHostsFetchedAt"
)

// seedReadTimeout bounds one read of the persisted copy by a running manager.
const seedReadTimeout = 10 * time.Second

// IPRangeStore persists the last successful GitHub IP-range fetch to a ConfigMap
// the GMC owns, so a restart can seed IPRangeCache before its first
// api.github.com/meta fetch instead of leaving every CIDR-mode pool with no GitHub
// egress until that fetch lands.
//
// Loading fails closed: a copy that is unreadable in any entry, empty, or stamped in
// the future seeds nothing, so the cache starts empty exactly as it would with no store.
// A copy MaxAge old or older seeds no ranges, only its storage accounts, which a running
// GMC also keeps however old they are. The cache stops serving a seed at fetchedAt+MaxAge
// unless a fetch replaces it first. Entries are not bounded in width: the store
// trusts whoever can write the ConfigMap, who can therefore widen CIDR-mode egress
// until the first fetch after a restart.
type IPRangeStore struct {
	// Reader reads the ConfigMap uncached: the manager cache watches no ConfigMap
	// but the egress destination allowlist, so this is the manager's API reader.
	Reader client.Reader
	// Writer creates and updates the ConfigMap.
	Writer    client.Writer
	Namespace string
	Name      string
	// Owner, when set, is written as the ConfigMap's owner so the GMC's Deployment
	// takes it with it on uninstall. Nil writes no owner.
	Owner *metav1.OwnerReference
	// MaxAge is the oldest a persisted set may be and still seed the cache, and how
	// long a seeded set is served. It matches the EgressRulesStale threshold, so a
	// seeded set never outlives the age at which a running GMC reports its own
	// ranges stale. Zero seeds nothing.
	MaxAge time.Duration
}

// IPRangeStoreData is the ConfigMap data of a persisted set: what Save writes
// and Load reads. The e2e suite builds the same data to seed a GMC that cannot
// fetch its own.
func IPRangeStoreData(meta GitHubMeta, fetchedAt time.Time) map[string]string {
	lines := make([]string, len(meta.CIDRs))
	for i := range meta.CIDRs {
		lines[i] = meta.CIDRs[i].String()
	}
	data := map[string]string{
		ipRangeStoreCIDRsKey:     strings.Join(lines, "\n"),
		ipRangeStoreFetchedAtKey: fetchedAt.UTC().Format(time.RFC3339Nano),
	}
	if len(meta.BlobHosts) > 0 {
		namedAt := meta.BlobHostsAt
		if namedAt.IsZero() {
			namedAt = fetchedAt
		}
		data[ipRangeStoreBlobHostsKey] = strings.Join(meta.BlobHosts, "\n")
		data[ipRangeStoreBlobHostsFetchedAtKey] = namedAt.UTC().Format(time.RFC3339Nano)
	}
	return data
}

// storedBlobHosts reads the storage accounts out of persisted data, with the time
// GitHub named them. Data with none is not an error: earlier GMC versions wrote none.
func storedBlobHosts(data map[string]string, now time.Time) ([]string, time.Time, error) {
	hosts := strings.Fields(data[ipRangeStoreBlobHostsKey])
	if len(hosts) == 0 {
		return nil, time.Time{}, nil
	}
	for _, h := range hosts {
		if !gitHubBlobHostPattern.MatchString(h) {
			return nil, time.Time{}, fmt.Errorf("read %s: %q is not a storage account hostname", ipRangeStoreBlobHostsKey, h)
		}
	}
	namedAt, err := time.Parse(time.RFC3339Nano, data[ipRangeStoreBlobHostsFetchedAtKey])
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("read %s: %w", ipRangeStoreBlobHostsFetchedAtKey, err)
	}
	if namedAt.After(now) {
		return nil, time.Time{}, fmt.Errorf("persisted storage accounts are stamped %s, in the future", namedAt.Format(time.RFC3339))
	}
	return hosts, namedAt, nil
}

// Save writes meta and the time of the fetch that returned it, creating the
// ConfigMap on first use. It keeps the persisted storage accounts where meta names none
// or older ones: the caller may never have read them.
func (s *IPRangeStore) Save(ctx context.Context, meta GitHubMeta, fetchedAt time.Time) error {
	data := IPRangeStoreData(meta, fetchedAt)

	var cm corev1.ConfigMap
	err := s.Reader.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: s.Name}, &cm)
	if apierrors.IsNotFound(err) {
		cm = corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: s.Namespace,
				Name:      s.Name,
				Labels:    map[string]string{"app.kubernetes.io/managed-by": "actions-gateway-gmc"},
			},
			Data: data,
		}
		s.ensureOwner(&cm)
		return s.Writer.Create(ctx, &cm)
	}
	if err != nil {
		return err
	}
	if hosts, namedAt, err := storedBlobHosts(cm.Data, fetchedAt); err == nil && len(hosts) > 0 {
		held := meta.BlobHostsAt
		if held.IsZero() {
			held = fetchedAt
		}
		if len(meta.BlobHosts) == 0 || namedAt.After(held) {
			meta.BlobHosts, meta.BlobHostsAt = hosts, namedAt
			data = IPRangeStoreData(meta, fetchedAt)
		}
	}
	cm.Data = data
	s.ensureOwner(&cm)
	return s.Writer.Update(ctx, &cm)
}

// ensureOwner adds Owner to cm unless an owner with its UID is already listed.
func (s *IPRangeStore) ensureOwner(cm *corev1.ConfigMap) {
	if s.Owner == nil {
		return
	}
	for _, ref := range cm.OwnerReferences {
		if ref.UID == s.Owner.UID {
			return
		}
	}
	cm.OwnerReferences = append(cm.OwnerReferences, *s.Owner)
}

// AdoptOwner adds Owner to the persisted ConfigMap when one exists without it, so
// helm uninstall removes a copy this GMC seeds from even if no fetch completes to
// Save over it. It adopts any copy it finds, including one Load refuses as too
// old. No ConfigMap, no Owner, or an Owner already listed writes nothing; the
// ConfigMap's data is never touched. A conflicting write (a second replica
// starting alongside) is re-read and retried.
func (s *IPRangeStore) AdoptOwner(ctx context.Context) error {
	if s.Owner == nil {
		return nil
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var cm corev1.ConfigMap
		if err := s.Reader.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: s.Name}, &cm); err != nil {
			return client.IgnoreNotFound(err)
		}
		owners := len(cm.OwnerReferences)
		s.ensureOwner(&cm)
		if len(cm.OwnerReferences) == owners {
			return nil
		}
		return s.Writer.Update(ctx, &cm)
	})
}

// Load returns the persisted set and its fetch time. No ConfigMap yields an empty
// set and no error; any reason to distrust the copy yields an error and nothing from
// it. The exception is age: past MaxAge the error comes with the storage accounts, which
// do not expire, and no ranges.
func (s *IPRangeStore) Load(ctx context.Context, now time.Time) (GitHubMeta, time.Time, error) {
	if s.MaxAge <= 0 {
		return GitHubMeta{}, time.Time{}, errors.New("no maximum age configured")
	}
	var cm corev1.ConfigMap
	if err := s.Reader.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: s.Name}, &cm); err != nil {
		return GitHubMeta{}, time.Time{}, client.IgnoreNotFound(err)
	}

	fetchedAt, err := time.Parse(time.RFC3339Nano, cm.Data[ipRangeStoreFetchedAtKey])
	if err != nil {
		return GitHubMeta{}, time.Time{}, fmt.Errorf("read %s: %w", ipRangeStoreFetchedAtKey, err)
	}
	if fetchedAt.After(now) {
		return GitHubMeta{}, time.Time{}, fmt.Errorf("persisted ranges are stamped %s, in the future", fetchedAt.Format(time.RFC3339))
	}
	var meta GitHubMeta
	if meta.BlobHosts, meta.BlobHostsAt, err = storedBlobHosts(cm.Data, now); err != nil {
		return GitHubMeta{}, time.Time{}, err
	}
	// At MaxAge the cache would already refuse to serve the ranges.
	if age := now.Sub(fetchedAt); age >= s.MaxAge {
		return meta, time.Time{}, fmt.Errorf("persisted ranges are %s old, past the %s limit", age.Round(time.Minute), s.MaxAge)
	}

	for line := range strings.SplitSeq(strings.TrimSpace(cm.Data[ipRangeStoreCIDRsKey]), "\n") {
		_, cidr, err := net.ParseCIDR(line)
		if err != nil {
			return GitHubMeta{}, time.Time{}, fmt.Errorf("read %s: %w", ipRangeStoreCIDRsKey, err)
		}
		meta.CIDRs = append(meta.CIDRs, *cidr)
	}
	return meta, fetchedAt, nil
}

// SeedCache loads the persisted set into cache, returning how many CIDRs it seeded.
// Ranges and storage accounts each replace what cache holds only when they are newer,
// so it is safe to call again beside a running refresh. An error can still have seeded
// the storage accounts; see Load.
func (s *IPRangeStore) SeedCache(ctx context.Context, cache *IPRangeCache, now time.Time) (int, error) {
	meta, fetchedAt, err := s.Load(ctx, now)
	cache.SetBlobHosts(meta.BlobHosts, meta.BlobHostsAt)
	if err != nil || len(meta.CIDRs) == 0 {
		return 0, err
	}
	if !cache.Seed(meta.CIDRs, fetchedAt, fetchedAt.Add(s.MaxAge)) {
		return 0, nil
	}
	return len(meta.CIDRs), nil
}

// SeedOnStart returns a controller source that reads the persisted set into cache
// before the controller's workers start, which on a leader-elected controller is when
// this replica takes the lead. A standby's cache is otherwise as old as its process, and
// can predate the first save. The read blocks the start on purpose, for at most
// seedReadTimeout. A failed read is logged, not returned: that would stop the manager.
func (s *IPRangeStore) SeedOnStart(cache *IPRangeCache) source.Source {
	return source.Func(func(ctx context.Context, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) error {
		if s == nil || cache == nil {
			return nil
		}
		ctx, cancel := context.WithTimeout(ctx, seedReadTimeout)
		defer cancel()
		if _, err := s.SeedCache(ctx, cache, time.Now()); err != nil {
			logf.FromContext(ctx).Error(err, "not seeding GitHub IP ranges from the persisted copy")
		}
		return nil
	})
}
