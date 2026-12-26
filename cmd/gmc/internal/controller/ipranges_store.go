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
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;create;update

// IPRangeStoreName is the ConfigMap, in the GMC's own namespace, holding the last
// successfully fetched GitHub IP-range set.
const IPRangeStoreName = "actions-gateway-gmc-ip-ranges"

// ConfigMap data keys of the persisted set: newline-separated CIDRs and storage
// account hostnames, and the RFC 3339 time of the fetch that returned the CIDRs. The
// hostnames can be older: a fetch that names none re-saves the last known list.
const (
	ipRangeStoreCIDRsKey     = "cidrs"
	ipRangeStoreBlobHostsKey = "blobHosts"
	ipRangeStoreFetchedAtKey = "fetchedAt"
)

// IPRangeStore persists the last successful GitHub IP-range fetch to a ConfigMap
// the GMC owns, so a restart can seed IPRangeCache before its first
// api.github.com/meta fetch instead of leaving every CIDR-mode pool with no GitHub
// egress until that fetch lands.
//
// Loading fails closed: a copy that is unreadable in any entry, empty, stamped in
// the future, or MaxAge old or older seeds nothing, so the cache starts empty exactly
// as it would with no store. The cache stops serving a seed at fetchedAt+MaxAge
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
	return map[string]string{
		ipRangeStoreCIDRsKey:     strings.Join(lines, "\n"),
		ipRangeStoreBlobHostsKey: strings.Join(meta.BlobHosts, "\n"),
		ipRangeStoreFetchedAtKey: fetchedAt.UTC().Format(time.RFC3339Nano),
	}
}

// Save writes meta and the time of the fetch that returned it, creating the
// ConfigMap on first use.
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
// it. A copy with no storage accounts is not one: earlier GMC versions wrote none.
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
	// At MaxAge the cache would already refuse to serve the seed.
	if age := now.Sub(fetchedAt); age >= s.MaxAge {
		return GitHubMeta{}, time.Time{}, fmt.Errorf("persisted ranges are %s old, past the %s limit", age.Round(time.Minute), s.MaxAge)
	}

	var cidrs []net.IPNet
	for line := range strings.SplitSeq(strings.TrimSpace(cm.Data[ipRangeStoreCIDRsKey]), "\n") {
		_, cidr, err := net.ParseCIDR(line)
		if err != nil {
			return GitHubMeta{}, time.Time{}, fmt.Errorf("read %s: %w", ipRangeStoreCIDRsKey, err)
		}
		cidrs = append(cidrs, *cidr)
	}
	blobHosts := strings.Fields(cm.Data[ipRangeStoreBlobHostsKey])
	for _, h := range blobHosts {
		if !gitHubBlobHostPattern.MatchString(h) {
			return GitHubMeta{}, time.Time{}, fmt.Errorf("read %s: %q is not a storage account hostname", ipRangeStoreBlobHostsKey, h)
		}
	}
	return GitHubMeta{CIDRs: cidrs, BlobHosts: blobHosts}, fetchedAt, nil
}

// SeedCache loads the persisted set into cache, returning how many CIDRs it seeded.
// It seeds nothing on error, and nothing into a cache a fetch has already filled.
func (s *IPRangeStore) SeedCache(ctx context.Context, cache *IPRangeCache, now time.Time) (int, error) {
	meta, fetchedAt, err := s.Load(ctx, now)
	if err != nil || len(meta.CIDRs) == 0 {
		return 0, err
	}
	if !cache.Seed(meta.CIDRs, fetchedAt, fetchedAt.Add(s.MaxAge)) {
		return 0, nil
	}
	cache.SetBlobHosts(meta.BlobHosts)
	return len(meta.CIDRs), nil
}
