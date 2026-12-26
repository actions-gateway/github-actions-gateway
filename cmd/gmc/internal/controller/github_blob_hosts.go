package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	gmcv2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// GitHubBlobEgress selects which Azure storage accounts a hostname allowlist (an
// FQDN-mode policy or the proxy's CONNECT allowlist) admits for GitHub's Actions
// results, logs, caches and artifacts. The zero value behaves as
// GitHubBlobEgressPublished.
type GitHubBlobEgress string

const (
	// GitHubBlobEgressPublished is the secure default: the accounts GitHub's /meta
	// names under domains.actions, plus the platform's additional ones.
	GitHubBlobEgressPublished GitHubBlobEgress = "Published"
	// GitHubBlobEgressWildcard admits every Azure storage account, so a worker can send
	// data to one an attacker owns.
	GitHubBlobEgressWildcard GitHubBlobEgress = "Wildcard"
)

const gitHubBlobWildcard = "*.blob.core.windows.net"

// gitHubBlobHostPattern matches one storage account's blob hostname and no wildcard,
// so neither GitHub's response, the persisted copy nor the flag can widen the
// published list.
var gitHubBlobHostPattern = regexp.MustCompile(`^[a-z0-9]{3,24}\.blob\.core\.windows\.net$`)

// ParseGitHubBlobEgress validates a --github-blob-egress value. Empty is Published;
// anything else unrecognized is an error.
func ParseGitHubBlobEgress(s string) (GitHubBlobEgress, error) {
	switch GitHubBlobEgress(s) {
	case "", GitHubBlobEgressPublished:
		return GitHubBlobEgressPublished, nil
	case GitHubBlobEgressWildcard:
		return GitHubBlobEgressWildcard, nil
	default:
		return "", fmt.Errorf("invalid --github-blob-egress %q: want %s or %s", s, GitHubBlobEgressPublished, GitHubBlobEgressWildcard)
	}
}

// ParseGitHubBlobHosts parses the comma-separated --additional-github-blob-hosts
// value. Every entry must be an exact <account>.blob.core.windows.net name.
func ParseGitHubBlobHosts(s string) ([]string, error) {
	var hosts []string
	for entry := range strings.SplitSeq(s, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if !gitHubBlobHostPattern.MatchString(entry) {
			return nil, fmt.Errorf("invalid --additional-github-blob-hosts entry %q: want an exact <account>.blob.core.windows.net name", entry)
		}
		hosts = append(hosts, entry)
	}
	return hosts, nil
}

// publishedBlobHosts reads the storage account names out of a /meta response's
// domains object, sorted. A shape it does not recognize yields none, so a change to
// this key never fails the CIDR refresh sharing the response.
func publishedBlobHosts(domains json.RawMessage) []string {
	var d struct {
		Actions []string `json:"actions"`
	}
	if err := json.Unmarshal(domains, &d); err != nil {
		return nil
	}
	return normalizeBlobHosts(slices.DeleteFunc(d.Actions, func(h string) bool {
		return !gitHubBlobHostPattern.MatchString(h)
	}))
}

// normalizeBlobHosts returns a sorted, deduplicated copy: the list reaches a pod
// template, where a reordering alone would roll the pool.
func normalizeBlobHosts(hosts []string) []string {
	out := slices.Clone(hosts)
	slices.Sort(out)
	return slices.Compact(out)
}

// gitHubBlobHosts returns the storage hostnames every hostname allowlist this
// reconciler emits must carry. With no published list loaded it returns only the
// additional hosts, never the wildcard.
func (r *EgressProxyReconciler) gitHubBlobHosts() []string {
	if r.GitHubBlobEgress == GitHubBlobEgressWildcard {
		return []string{gitHubBlobWildcard}
	}
	hosts := slices.Clone(r.AdditionalGitHubBlobHosts)
	if r.IPCache != nil {
		hosts = append(hosts, r.IPCache.BlobHosts()...)
	}
	return normalizeBlobHosts(hosts)
}

// usesPublishedBlobHosts reports whether ep carries a hostname allowlist built from
// GitHub's published storage accounts: an FQDN-mode policy the GMC manages, or the
// proxy's CONNECT allowlist in any mode.
func (r *EgressProxyReconciler) usesPublishedBlobHosts(ep *gmcv2.EgressProxy) bool {
	if r.GitHubBlobEgress == GitHubBlobEgressWildcard {
		return false
	}
	managed := ep.Spec.ManagedNetworkPolicy == nil || *ep.Spec.ManagedNetworkPolicy
	return managed && !egressUsesCIDR(ep.Spec) || hasConnectAllowlist(ep)
}

// requeueOnBlobHostChange queues every pool that carries the published storage
// accounts each time the list changes. It is a source.Func, so it must not block.
func (r *EgressProxyReconciler) requeueOnBlobHostChange(ctx context.Context, q workqueue.TypedRateLimitingInterface[reconcile.Request]) error {
	if r.IPCache == nil || r.GitHubBlobEgress == GitHubBlobEgressWildcard {
		return nil
	}
	changed := r.IPCache.BlobHostsChanged()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-changed:
			}
			// Taken before the list, so a change during it wakes the next pass.
			changed = r.IPCache.BlobHostsChanged()
			for {
				err := r.queuePublishedBlobHostPools(ctx, q)
				if err == nil {
					break
				}
				logf.FromContext(ctx).Error(err, "list EgressProxies to requeue on a GitHub storage account change")
				select {
				case <-ctx.Done():
					return
				case <-time.After(30 * time.Second):
				}
			}
		}
	}()
	return nil
}

func (r *EgressProxyReconciler) queuePublishedBlobHostPools(ctx context.Context, q workqueue.TypedRateLimitingInterface[reconcile.Request]) error {
	var list gmcv2.EgressProxyList
	if err := r.List(ctx, &list); err != nil {
		return err
	}
	for i := range list.Items {
		if r.usesPublishedBlobHosts(&list.Items[i]) {
			q.Add(reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
		}
	}
	return nil
}
