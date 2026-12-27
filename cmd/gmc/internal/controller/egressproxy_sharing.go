package controller

// Cross-namespace EgressProxy sharing (§H.9). Consent is provider-side: the proxy
// owner lists consumer namespaces in spec.sharing.allowedNamespaces, and a
// consumer naming the proxy from the other side never authorizes the reference.
//
// The AGC's cache is pinned to its own tenant namespace, so it cannot read a
// remote EgressProxy. The GMC projects the proxy's CA certificate (the public
// half, never the key) and connection facts into each granted namespace as a
// ConfigMap, whose presence IS the grant: a revoked grant deletes it and fails
// the consumer closed.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/actions-gateway/github-actions-gateway/api/apinames"
	"github.com/actions-gateway/github-actions-gateway/api/proxyprojection"
	gmcv2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	// Keys in a projected share ConfigMap. caCertKey holds the proxy's public
	// certificate; the rest are the connection facts a consumer would otherwise have
	// had to read off the EgressProxy object.
	shareCACertKey   = "ca.crt"
	shareHostKey     = "proxy-host"
	sharePortKey     = "proxy-port"
	shareNoProxyKey  = "no-proxy"
	shareProxyNSKey  = proxyprojection.NamespaceKey
	shareProxyNamKey = proxyprojection.NameKey
	// shareAuditLoggingKey carries the provider's spec.auditLogging, the source half
	// of the egress-audit join, which the consumer's AGC cannot otherwise read.
	// It is a fact about the pool's records, not a grant of anything.
	shareAuditLoggingKey = "audit-logging"

	// Labels identifying a projected share ConfigMap. The GMC lists by
	// labelShareManaged to find projections it owns — including ones in namespaces a
	// revoked grant no longer names, which is what makes cleanup complete.
	labelShareManaged  = "actions-gateway/proxy-share"
	labelShareProxyNS  = "actions-gateway/proxy-namespace"
	labelShareProxyNam = "actions-gateway/proxy-name"
)

// proxyShareGranted reports whether ep consents to being referenced from
// consumerNS. Absent or empty sharing denies: a namespace must never gain access it
// did not previously have because a field was left unset.
//
// A same-namespace reference is not this function's business — callers short-circuit
// it before asking, since colocated use needs no grant.
func proxyShareGranted(ep *gmcv2.EgressProxy, consumerNS string) bool {
	if ep.Spec.Sharing == nil || consumerNS == "" {
		return false
	}
	return slices.Contains(ep.Spec.Sharing.AllowedNamespaces, consumerNS)
}

// ProxyShareGranted is proxyShareGranted for the admission webhooks, so the
// noProxyCIDRs guard counts a cross-namespace referrer by the same consent test the
// reconciler binds it with.
func ProxyShareGranted(ep *gmcv2.EgressProxy, consumerNS string) bool {
	return proxyShareGranted(ep, consumerNS)
}

// sharedProxyNotGrantedMessage is the ProxyShareNotGranted message for a
// cross-namespace proxy reference. It does not say whether the proxy exists, since a
// tenant can name any namespace; the AGC reports the same text for a RunnerSet.
func sharedProxyNotGrantedMessage(proxyName, proxyNS, consumerNS string) string {
	return fmt.Sprintf("EgressProxy %q in namespace %q is not shared with namespace %q: it does not exist there, "+
		"or its spec.sharing.allowedNamespaces does not list this namespace", proxyName, proxyNS, consumerNS)
}

// proxyShareConfigMapName is the name a projected share ConfigMap takes in a consumer
// namespace. applyProjectedConfigMap writes its legacy name beside it.
func proxyShareConfigMapName(proxyNamespace, proxyName string) string {
	return apinames.Projection(apinames.ProxyShare, proxyNamespace, proxyName)
}

// proxyShareServiceHost is the in-cluster DNS name a consumer dials to reach the
// proxy. Same derivation the AGC uses for a colocated proxy, with the provider's
// namespace substituted.
func proxyShareServiceHost(ep *gmcv2.EgressProxy) string {
	return fmt.Sprintf("%s.%s.svc.cluster.local", proxyResourceName(ep), ep.Namespace)
}

// buildProxyShareConfigMap constructs the projection written into one granted
// consumer namespace. caPEM is the proxy's public certificate; the private key is
// never read here and never leaves the provider namespace.
//
// It carries no owner reference: cross-namespace owner references are not honoured
// by the apiserver's garbage collector (an owner must be in the same namespace, or
// cluster-scoped), so a dangling reference would make the object un-GC-able. The
// reconciler prunes these explicitly instead — see pruneProxyShares.
func buildProxyShareConfigMap(ep *gmcv2.EgressProxy, consumerNS string, caPEM []byte) *corev1.ConfigMap {
	noProxy := ""
	if cidrs := ep.Spec.NoProxyCIDRs; len(cidrs) > 0 {
		noProxy = strings.Join(cidrs, ",")
	}
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      proxyShareConfigMapName(ep.Namespace, ep.Name),
			Namespace: consumerNS,
			Labels: map[string]string{
				labelManagedBy:     labelManagerValue,
				labelShareManaged:  "true",
				labelShareProxyNS:  ep.Namespace,
				labelShareProxyNam: ep.Name,
			},
		},
		Data: map[string]string{
			shareCACertKey:       string(caPEM),
			shareHostKey:         proxyShareServiceHost(ep),
			sharePortKey:         fmt.Sprintf("%d", proxyPort),
			shareNoProxyKey:      noProxy,
			shareProxyNSKey:      ep.Namespace,
			shareProxyNamKey:     ep.Name,
			shareAuditLoggingKey: ep.Spec.AuditLogging,
		},
	}
}

// consumerNamespacesFor returns the namespaces this proxy must project into: those
// that both hold a referrer naming it cross-namespace AND appear in its
// allowedNamespaces. Sorted and deduplicated.
//
// Intersecting the two is what keeps the grant meaningful. Projecting into every
// granted namespace would publish trust material into namespaces that never asked
// for it; projecting into every referring namespace would hand out the CA on the
// consumer's say-so, which is the consent bypass this whole mechanism exists to
// prevent.
func consumerNamespacesFor(ctx context.Context, c client.Client, ep *gmcv2.EgressProxy) ([]string, error) {
	if ep.Spec.Sharing == nil || len(ep.Spec.Sharing.AllowedNamespaces) == 0 {
		return nil, nil
	}

	var gateways gmcv2.ActionsGatewayList
	if err := c.List(ctx, &gateways); err != nil {
		return nil, fmt.Errorf("list ActionsGateways: %w", err)
	}
	var runnerSets gmcv2.RunnerSetList
	if err := c.List(ctx, &runnerSets); err != nil {
		return nil, fmt.Errorf("list RunnerSets: %w", err)
	}

	var namespaces []string
	names := func(refNS, refName, referrerNS string) {
		if refName != ep.Name || refNS == "" || refNS != ep.Namespace {
			return
		}
		if referrerNS == ep.Namespace || !proxyShareGranted(ep, referrerNS) {
			return
		}
		namespaces = append(namespaces, referrerNS)
	}
	for i := range gateways.Items {
		gw := &gateways.Items[i]
		if gw.Spec.DefaultProxyRef != nil {
			names(gw.Spec.DefaultProxyRef.Namespace, gw.Spec.DefaultProxyRef.Name, gw.Namespace)
		}
	}
	for i := range runnerSets.Items {
		rs := &runnerSets.Items[i]
		if rs.Spec.ProxyRef != nil {
			names(rs.Spec.ProxyRef.Namespace, rs.Spec.ProxyRef.Name, rs.Namespace)
		}
	}

	slices.Sort(namespaces)
	return slices.Compact(namespaces), nil
}

// grantedRemoteProxies returns the cross-namespace proxies this gateway's egress
// policies must reach: the gateway's own defaultProxyRef plus the proxyRef of
// every RunnerSet bound to it, keeping only references the provider has
// consented to, as defence in depth (docs/design/appendix-h-v2-api-decomposition.md
// §H.9).
//
// A read failure is returned rather than swallowed: returning nothing would strip
// working egress rules from a live policy.
func grantedRemoteProxies(ctx context.Context, c client.Client, ag *gmcv2.ActionsGateway) ([]remoteProxy, error) {
	refs := map[remoteProxy]struct{}{}
	remote := func(ref *gmcv2.ProxyObjectRef) {
		if ref != nil && ref.Namespace != "" && ref.Namespace != ag.Namespace {
			refs[remoteProxy{Namespace: ref.Namespace, Name: ref.Name}] = struct{}{}
		}
	}
	remote(ag.Spec.DefaultProxyRef)

	var runnerSets gmcv2.RunnerSetList
	if err := c.List(ctx, &runnerSets, client.InNamespace(ag.Namespace)); err != nil {
		return nil, fmt.Errorf("list RunnerSets: %w", err)
	}
	for i := range runnerSets.Items {
		rs := &runnerSets.Items[i]
		if rs.Spec.GatewayRef.Name == ag.Name {
			remote(rs.Spec.ProxyRef)
		}
	}

	var granted []remoteProxy
	for ref := range refs {
		var ep gmcv2.EgressProxy
		if err := c.Get(ctx, types.NamespacedName{Namespace: ref.Namespace, Name: ref.Name}, &ep); err != nil {
			if apierrors.IsNotFound(err) {
				continue // the reference's own NotFound condition reports this
			}
			return nil, fmt.Errorf("read EgressProxy %s/%s: %w", ref.Namespace, ref.Name, err)
		}
		if proxyShareGranted(&ep, ag.Namespace) {
			granted = append(granted, ref)
		}
	}
	slices.SortFunc(granted, func(a, b remoteProxy) int {
		if a.Namespace != b.Namespace {
			return strings.Compare(a.Namespace, b.Namespace)
		}
		return strings.Compare(a.Name, b.Name)
	})
	return granted, nil
}

// remoteProxy identifies one EgressProxy pool in another namespace. Both halves are
// carried so the egress peer can select that pool by its identity label rather than
// every proxy pod in the namespace: two pools can sit in one provider namespace and
// grant different consumers.
type remoteProxy struct {
	Namespace string
	Name      string
}

// reconcileProxyShares projects the proxy's CA and connection facts into every
// namespace entitled to them, and prunes projections that are no longer entitled.
// Pruning runs even when the proxy grants nothing, so clearing allowedNamespaces
// revokes access rather than merely stopping refreshes. It also runs when a
// projection fails: gmc-tenant-resource-guard denies one into a namespace that is
// not a marked tenant, and that denial must not hold up another namespace's
// revocation.
func (r *EgressProxyReconciler) reconcileProxyShares(ctx context.Context, ep *gmcv2.EgressProxy) error {
	wanted, err := consumerNamespacesFor(ctx, r.Client, ep)
	if err != nil {
		return err
	}

	var projectErrs []error
	if len(wanted) > 0 {
		var tlsSecret corev1.Secret
		if err := r.Get(ctx, types.NamespacedName{
			Namespace: ep.Namespace, Name: egressProxyTLSSecretName(ep),
		}, &tlsSecret); err != nil {
			return fmt.Errorf("read proxy TLS Secret for share projection: %w", err)
		}
		// Re-validated here rather than trusted from ensureProxyCert, since the Secret
		// can change between the two reads; only the re-encoded leaf crosses the
		// namespace boundary. A refused Secret projects nothing but still prunes.
		cert, err := parseIssuedEgressProxyCert(ep.Namespace, proxyResourceName(ep), tlsSecret.Data)
		if err != nil {
			projectErrs = append(projectErrs, fmt.Errorf("proxy TLS Secret %q is not the GMC-issued certificate: %w", egressProxyTLSSecretName(ep), err))
		} else {
			caPEM := encodeCertPEM(cert.Raw)
			for _, ns := range wanted {
				if _, err := r.applyProjectedConfigMap(ctx, apinames.ProxyShare, buildProxyShareConfigMap(ep, ns, caPEM)); err != nil {
					projectErrs = append(projectErrs, fmt.Errorf("project proxy share into %q: %w", ns, err))
				}
			}
		}
	}

	return errors.Join(append(projectErrs, r.pruneProxyShares(ctx, ep, wanted))...)
}

// shareReader returns the uncached reader used for projected share ConfigMaps, or
// the cached client when none is wired (unit tests).
func (r *EgressProxyReconciler) shareReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// applyProxyShare creates or updates one projected share ConfigMap.
func (r *EgressProxyReconciler) applyProxyShare(ctx context.Context, desired *corev1.ConfigMap) error {
	var existing corev1.ConfigMap
	err := r.shareReader().Get(ctx, client.ObjectKeyFromObject(desired), &existing)
	if apierrors.IsNotFound(err) {
		return r.Create(ctx, desired)
	}
	if err != nil {
		return err
	}
	if err := r.checkProjectionOwner(ctx, &existing, desired); err != nil {
		return err
	}
	mergeLabels(&existing, desired.Labels)
	existing.Data = desired.Data
	return r.Update(ctx, &existing)
}

// applyProjectedConfigMap writes desired under its own name and its legacy one, which
// is the only one an AGC of v2.2 or earlier reads. legacyHeld reports whether the
// legacy name is this pool's: another pool that derives it may already hold it, and
// then only an AGC that reads the current name resolves this pool.
//
// TODO(Q1522): write only the current name, and delete the legacy one after it.
func (r *EgressProxyReconciler) applyProjectedConfigMap(ctx context.Context, kind string, desired *corev1.ConfigMap) (legacyHeld bool, err error) {
	legacy := desired.DeepCopy()
	legacy.Name = apinames.LegacyProjection(kind, desired.Data[shareProxyNSKey], desired.Data[shareProxyNamKey])
	switch err := r.applyProxyShare(ctx, legacy); {
	case err == nil:
		legacyHeld = true
		desired.Data[proxyprojection.LegacyNameKey] = legacy.Name
	case errors.Is(err, errProjectionNameCollision):
		logf.FromContext(ctx).Info("another EgressProxy holds this pool's legacy projection name; only an AGC older than v2.3 needs it", "error", err.Error())
	default:
		return false, err
	}
	return legacyHeld, r.applyProxyShare(ctx, desired)
}

// isProjectionName reports whether name is one the GMC writes a projection of kind
// under for ep. The projections' labels are settable by any tenant, so the name is what
// marks a labelled object as this pool's.
func isProjectionName(name, kind string, ep *gmcv2.EgressProxy) bool {
	return name == apinames.Projection(kind, ep.Namespace, ep.Name) ||
		name == apinames.LegacyProjection(kind, ep.Namespace, ep.Name)
}

// errProjectionNameCollision marks a legacy projection name another pool already
// holds; overwriting it would hand one pool's consumer the other pool's facts. The
// pool that wrote first keeps it. No two pools share a current name.
var errProjectionNameCollision = errors.New("projection name collides with another EgressProxy's")

// checkProjectionOwner refuses to overwrite existing when its labels name another
// EgressProxy that could have written it: one that exists, derives existing's name,
// and is colocated with or grants existing's namespace. Any other label is drift and
// is healed. A tenant can write labels in its own namespace, so deferring on a label
// alone would stop the GMC restoring the projection, and deferring on existence alone
// would tell the tenant which pools exist in another namespace.
func (r *EgressProxyReconciler) checkProjectionOwner(ctx context.Context, existing, desired client.Object) error {
	have, want := existing.GetLabels(), desired.GetLabels()
	ns, name := have[labelShareProxyNS], have[labelShareProxyNam]
	if (ns == "" && name == "") || (ns == want[labelShareProxyNS] && name == want[labelShareProxyNam]) {
		return nil
	}
	if existing.GetName() != apinames.LegacyProjection(apinames.ProxyShare, ns, name) &&
		existing.GetName() != apinames.LegacyProjection(apinames.ProxyAttribution, ns, name) {
		return nil
	}
	var other gmcv2.EgressProxy
	if err := r.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, &other); err != nil {
		if apierrors.IsNotFound(err) || apierrors.IsBadRequest(err) {
			return nil
		}
		return err
	}
	if other.Namespace != existing.GetNamespace() && !proxyShareGranted(&other, existing.GetNamespace()) {
		return nil
	}
	return fmt.Errorf("%w: %q in namespace %q is EgressProxy %s/%s's projection, not %s/%s's",
		errProjectionNameCollision, existing.GetName(), existing.GetNamespace(),
		ns, name, want[labelShareProxyNS], want[labelShareProxyNam])
}

// pruneProxyShares deletes this proxy's projections from every namespace not in
// keep. It lists by the proxy-identifying labels rather than iterating the previous
// grant list, so a projection is reclaimed even if the grant that created it was
// removed while the controller was down.
func (r *EgressProxyReconciler) pruneProxyShares(ctx context.Context, ep *gmcv2.EgressProxy, keep []string) error {
	var existing corev1.ConfigMapList
	if err := r.shareReader().List(ctx, &existing, client.MatchingLabels{
		labelShareManaged:  "true",
		labelShareProxyNS:  ep.Namespace,
		labelShareProxyNam: ep.Name,
	}); err != nil {
		return fmt.Errorf("list projected proxy shares: %w", err)
	}
	for i := range existing.Items {
		cm := &existing.Items[i]
		if slices.Contains(keep, cm.Namespace) || !isProjectionName(cm.Name, apinames.ProxyShare, ep) {
			continue
		}
		if err := r.Delete(ctx, cm); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("revoke proxy share in %q: %w", cm.Namespace, err)
		}
	}
	return nil
}

// withdrawProjections removes a pool's share and attribution projections from
// every consumer namespace and blanks its client certificates, for a pool that is
// gone or being deleted. Garbage collection never reaches them, as they carry no
// owner reference.
func (r *EgressProxyReconciler) withdrawProjections(ctx context.Context, pool types.NamespacedName) error {
	gone := &gmcv2.EgressProxy{ObjectMeta: metav1.ObjectMeta{Namespace: pool.Namespace, Name: pool.Name}}
	failed, err := r.reconcileAttributionProjections(ctx, gone, nil, nil, false, nil)
	if err != nil {
		failed = append(failed, err)
	}
	if err := r.pruneProxyShares(ctx, gone, nil); err != nil {
		failed = append(failed, err)
	}
	return errors.Join(failed...)
}

// requeueProjectedPools queues, once at start, every pool a projection names, so
// a pool deleted while the GMC was down, with no referrer left to requeue it, still
// has its projections withdrawn. It is a source.Func, so it must not block.
func (r *EgressProxyReconciler) requeueProjectedPools(ctx context.Context, q workqueue.TypedRateLimitingInterface[reconcile.Request]) error {
	go func() {
		for {
			pools, err := r.projectedPools(ctx)
			if err == nil {
				for _, pool := range pools {
					q.Add(reconcile.Request{NamespacedName: pool})
				}
				return
			}
			logf.FromContext(ctx).Error(err, "list projections to requeue the pools they name")
			select {
			case <-ctx.Done():
				return
			case <-time.After(30 * time.Second):
			}
		}
	}()
	return nil
}

// projectedPools lists every pool named by a share or attribution projection in
// any namespace.
func (r *EgressProxyReconciler) projectedPools(ctx context.Context) ([]types.NamespacedName, error) {
	pools := map[types.NamespacedName]bool{}
	for _, managed := range []string{labelShareManaged, labelAttributionManaged} {
		var cms corev1.ConfigMapList
		if err := r.shareReader().List(ctx, &cms, client.MatchingLabels{managed: "true"}); err != nil {
			return nil, err
		}
		for i := range cms.Items {
			pool := types.NamespacedName{Namespace: cms.Items[i].Labels[labelShareProxyNS], Name: cms.Items[i].Labels[labelShareProxyNam]}
			if pool.Namespace != "" && pool.Name != "" {
				pools[pool] = true
			}
		}
	}
	return slices.Collect(maps.Keys(pools)), nil
}
