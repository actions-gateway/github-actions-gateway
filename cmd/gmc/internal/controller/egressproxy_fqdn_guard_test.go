package controller

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	gmcv2 "github.com/actions-gateway/github-actions-gateway/api/v2"
)

// dropDomains does to a policy what a server without destination.domains does.
func dropDomains(t *testing.T, obj client.Object) {
	t.Helper()
	u := obj.(*unstructured.Unstructured)
	egress, _, err := unstructured.NestedSlice(u.Object, "spec", "egress")
	require.NoError(t, err)
	for _, r := range egress {
		delete(r.(map[string]interface{})["destination"].(map[string]interface{}), "domains")
	}
	require.NoError(t, unstructured.SetNestedSlice(u.Object, egress, "spec", "egress"))
}

func storedCalicoPolicy(t *testing.T, c client.Client, ep *gmcv2.EgressProxy) *unstructured.Unstructured {
	t.Helper()
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(calicoNetworkPolicyGVK)
	err := c.Get(context.Background(), client.ObjectKey{Namespace: ep.Namespace, Name: egressProxyFQDNPolicyName(ep)}, u)
	if apierrors.IsNotFound(err) {
		return nil
	}
	require.NoError(t, err)
	return u
}

func TestApplyFQDNPolicy_Calico(t *testing.T) {
	policies := schema.GroupResource{Group: "projectcalico.org", Resource: "networkpolicies"}
	unknownField := apierrors.NewBadRequest(`strict decoding error: unknown field "spec.egress[4].destination.domains"`)
	timeout := apierrors.NewServerTimeout(policies, "patch", 1)

	for _, tc := range []struct {
		name string
		// stored is the policy held before the reconcile: "", "open" or "filtered".
		stored string
		// writeErr fails every write; ignoresStrict drops the domains instead.
		writeErr      error
		ignoresStrict bool
		deleteErr     error

		wantStored        bool
		wantUnenforceable bool
		wantErr           error
	}{
		{name: "a CNI with domains keeps the policy", wantStored: true},
		{name: "a refused field on a new pool", writeErr: unknownField, wantUnenforceable: true, wantErr: unknownField},
		{name: "a refused field removes the open policy", stored: "open", writeErr: unknownField, wantUnenforceable: true, wantErr: unknownField},
		{name: "a server that ignores strict validation", ignoresStrict: true, wantUnenforceable: true},
		{name: "any failed write removes the open policy", stored: "open", writeErr: timeout, wantUnenforceable: true, wantErr: timeout},
		{name: "a failed write leaves a filtered policy alone", stored: "filtered", writeErr: timeout, wantStored: true, wantErr: timeout},
		{name: "an open policy that cannot be removed is reported", stored: "open", writeErr: unknownField, deleteErr: errors.New("no delete"), wantStored: true, wantErr: unknownField},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ep := newEP("shared", "team-a", nil)
			builder := fake.NewClientBuilder().WithScheme(egressProxyTestScheme(t)).WithObjects(ep)
			if tc.stored != "" {
				p := buildEgressProxyCalicoNetworkPolicy(ep, []string{"ghes.example.com"})
				if tc.stored == "open" {
					dropDomains(t, p)
				}
				builder = builder.WithObjects(p)
			}
			write := func(obj client.Object, do func() error) error {
				if tc.writeErr != nil {
					return tc.writeErr
				}
				if tc.ignoresStrict {
					dropDomains(t, obj)
				}
				return do()
			}
			c := builder.WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, w client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					return write(obj, func() error { return w.Create(ctx, obj, opts...) })
				},
				Patch: func(ctx context.Context, w client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					return write(obj, func() error { return w.Patch(ctx, obj, patch, opts...) })
				},
				Delete: func(ctx context.Context, w client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if tc.deleteErr != nil {
						return tc.deleteErr
					}
					return w.Delete(ctx, obj, opts...)
				},
			}).Build()

			r := &EgressProxyReconciler{Client: c, Scheme: c.Scheme()}
			err := r.applyFQDNPolicy(context.Background(), ep, buildEgressProxyCalicoNetworkPolicy(ep, nil))

			var unenforceable *fqdnUnenforceableError
			assert.Equal(t, tc.wantUnenforceable, errors.As(err, &unenforceable), "unenforceable, got %v", err)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr, "the server's error must survive")
			}
			if !tc.wantUnenforceable && tc.wantErr == nil {
				require.NoError(t, err)
			}
			if tc.deleteErr != nil {
				require.ErrorIs(t, err, tc.deleteErr)
			}
			assert.Equal(t, tc.wantStored, storedCalicoPolicy(t, c, ep) != nil, "policy stored")
		})
	}
}

// An open policy from an earlier release goes in the first reconcile, whichever other
// step of that reconcile fails.
func TestEgressProxyReconcile_OpenCalicoPolicyGoesWhateverElseFails(t *testing.T) {
	refused := errors.New("refused")
	fqdn := func(ep *gmcv2.EgressProxy) { ep.Spec.EgressPolicyMode = gmcv2.EgressPolicyModeFQDN }
	cidr := func(ep *gmcv2.EgressProxy) { ep.Spec.EgressPolicyMode = gmcv2.EgressPolicyModeCIDR }
	is := func(kind string) func(client.Object) bool {
		return func(obj client.Object) bool {
			gvk, err := apiutil.GVKForObject(obj, egressProxyTestScheme(t))
			return err == nil && gvk.Kind == kind && gvk.Group != calicoNetworkPolicyGVK.Group
		}
	}
	for _, tc := range []struct {
		name    string
		mode    func(*gmcv2.EgressProxy)
		backend FQDNBackend
		fails   func(client.Object) bool
		listErr error
		// undeletable fails the delete of the objects it matches.
		undeletable func(client.Object) bool
		noBase      bool
		wantKept    bool
	}{
		{name: "nothing else fails", mode: cidr, backend: FQDNBackendCalico},
		{name: "backend moved to cilium, whose policy is refused", mode: fqdn, backend: FQDNBackendCilium, fails: is("CiliumNetworkPolicy")},
		{name: "backend moved to gke, whose policy is refused", mode: fqdn, backend: FQDNBackendGKE, fails: is("FQDNNetworkPolicy")},
		{name: "Deployment refused", mode: fqdn, backend: FQDNBackendCalico, fails: is("Deployment")},
		{name: "Deployment refused after the move to CIDR", mode: cidr, backend: FQDNBackendCalico, fails: is("Deployment")},
		{name: "certificate refused", mode: fqdn, backend: FQDNBackendCalico, fails: is("Secret")},
		{name: "base policy refused", mode: cidr, backend: FQDNBackendCalico, fails: is("NetworkPolicy")},
		{name: "gateways cannot be listed", mode: fqdn, backend: FQDNBackendCalico, listErr: refused},
		{name: "another backend's policy cannot be deleted", mode: cidr, backend: FQDNBackendCalico, undeletable: is("CiliumNetworkPolicy")},
		{name: "base policy refused and none stored", mode: fqdn, backend: FQDNBackendCalico, fails: is("NetworkPolicy"), noBase: true, wantKept: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ep := newEP("shared", "team-a", tc.mode)
			open := buildEgressProxyCalicoNetworkPolicy(ep, nil)
			dropDomains(t, open)
			objs := []client.Object{ep, open}
			if !tc.noBase {
				objs = append(objs, buildEgressProxyNetworkPolicy(ep, []net.IPNet{parseCIDR(t, "192.30.252.0/22")}))
			}
			fails := func(obj client.Object) bool { return tc.fails != nil && tc.fails(obj) }
			c := fake.NewClientBuilder().WithScheme(egressProxyTestScheme(t)).WithObjects(objs...).WithStatusSubresource(ep).
				WithInterceptorFuncs(interceptor.Funcs{
					Create: func(ctx context.Context, w client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						if fails(obj) {
							return refused
						}
						return w.Create(ctx, obj, opts...)
					},
					Patch: func(ctx context.Context, w client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if fails(obj) {
							return refused
						}
						return w.Patch(ctx, obj, patch, opts...)
					},
					List: func(ctx context.Context, w client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if _, ok := list.(*gmcv2.ActionsGatewayList); ok && tc.listErr != nil {
							return tc.listErr
						}
						return w.List(ctx, list, opts...)
					},
					Delete: func(ctx context.Context, w client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						if tc.undeletable != nil && tc.undeletable(obj) {
							return refused
						}
						return w.Delete(ctx, obj, opts...)
					},
				}).Build()
			r := &EgressProxyReconciler{Client: c, Scheme: c.Scheme(), IPCache: &IPRangeCache{}, ProxyImage: "proxy:test", FQDNBackend: tc.backend}
			_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ep)})
			if tc.fails != nil || tc.listErr != nil || tc.undeletable != nil {
				require.ErrorIs(t, err, refused, "the case must fail the step it names")
			}
			stored := storedCalicoPolicy(t, c, ep)
			assert.Equal(t, tc.wantKept, stored != nil && calicoEgressIsOpen(stored), "open policy stored")
		})
	}
}

// A step that fails before the FQDN policy is reached must not cost a pool on Calico
// Enterprise its working policy.
func TestEgressProxyReconcile_EarlyFailureKeepsAFilteringCalicoPolicy(t *testing.T) {
	refused := errors.New("refused")
	ep := newEP("shared", "team-a", func(ep *gmcv2.EgressProxy) { ep.Spec.EgressPolicyMode = gmcv2.EgressPolicyModeFQDN })
	c := fake.NewClientBuilder().WithScheme(egressProxyTestScheme(t)).WithStatusSubresource(ep).
		WithObjects(ep, buildEgressProxyCalicoNetworkPolicy(ep, nil),
			buildEgressProxyNetworkPolicy(ep, []net.IPNet{parseCIDR(t, "192.30.252.0/22")})).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, w client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*corev1.Secret); ok {
					return refused
				}
				return w.Create(ctx, obj, opts...)
			},
		}).Build()
	r := &EgressProxyReconciler{Client: c, Scheme: c.Scheme(), IPCache: &IPRangeCache{}, ProxyImage: "proxy:test", FQDNBackend: FQDNBackendCalico}
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ep)})
	require.ErrorIs(t, err, refused, "the certificate step must fail")
	assert.NotNil(t, storedCalicoPolicy(t, c, ep), "the filtering policy must stay")
}

// A policy the server will never accept must not stop the pool's other children.
func TestEgressProxyReconcile_RefusedFQDNPolicyStallsNoOtherChild(t *testing.T) {
	ep := newEP("shared", "team-a", func(ep *gmcv2.EgressProxy) { ep.Spec.EgressPolicyMode = gmcv2.EgressPolicyModeFQDN })
	refused := apierrors.NewBadRequest(`strict decoding error: unknown field "spec.egress[4].destination.domains"`)
	c := fake.NewClientBuilder().WithScheme(egressProxyTestScheme(t)).WithObjects(ep).WithStatusSubresource(ep).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, w client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if obj.GetObjectKind().GroupVersionKind() == calicoNetworkPolicyGVK {
					return refused
				}
				return w.Create(ctx, obj, opts...)
			},
		}).Build()
	r := &EgressProxyReconciler{Client: c, Scheme: c.Scheme(), IPCache: &IPRangeCache{}, ProxyImage: "proxy:test",
		FQDNBackend: FQDNBackendCalico, EnableServiceMonitor: true}
	key := client.ObjectKeyFromObject(ep)
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
	require.ErrorIs(t, err, refused)

	var got gmcv2.EgressProxy
	require.NoError(t, c.Get(context.Background(), key, &got))
	degraded := meta.FindStatusCondition(got.Status.Conditions, gmcv2.ConditionDegraded)
	require.NotNil(t, degraded)
	assert.Equal(t, gmcv2.ReasonFQDNPolicyUnenforceable, degraded.Reason)

	sm := &unstructured.Unstructured{}
	sm.SetGroupVersionKind(serviceMonitorGVK)
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: ep.Namespace, Name: egressProxyMetricsServiceMonitorName(ep)}, sm),
		"the ServiceMonitor is the step after the policy")
}

// Calico's tier check refuses every verb on its policies. Where it runs before the
// lookup, a refused delete does not show that a policy is stored.
func TestEgressProxyReconcile_CalicoTierRefusal(t *testing.T) {
	policies := schema.GroupResource{Group: "projectcalico.org", Resource: "networkpolicies"}
	isCalico := func(obj client.Object) bool {
		return obj.GetObjectKind().GroupVersionKind() == calicoNetworkPolicyGVK
	}
	for _, tc := range []struct {
		name    string
		backend FQDNBackend
		mode    gmcv2.EgressPolicyMode
		// checksFirst refuses before looking the policy up, as Calico 3.29 to 3.31 do.
		checksFirst bool
		stored      bool
		// otherErr replaces the refusal of the delete.
		otherErr error
		// ciliumRefused refuses the delete of the Cilium policy too.
		ciliumRefused bool

		wantDegraded bool
		wantNote     bool
	}{
		{name: "checked first, no backend", checksFirst: true, wantNote: true},
		{name: "checked first, backend none", backend: FQDNBackendNone, checksFirst: true, wantNote: true},
		{name: "checked first, FQDN pool on cilium", backend: FQDNBackendCilium, mode: gmcv2.EgressPolicyModeFQDN, checksFirst: true, wantNote: true},
		{name: "checked first, a policy left by an earlier backend", checksFirst: true, stored: true, wantNote: true},
		{name: "checked first, backend calico", backend: FQDNBackendCalico, checksFirst: true, wantDegraded: true},
		{name: "looked up first, none stored"},
		{name: "looked up first, a stored policy that cannot be removed", stored: true, wantDegraded: true},
		{name: "another failure", checksFirst: true, otherErr: errors.New("timeout"), wantDegraded: true},
		{name: "another backend's policy refused too", checksFirst: true, ciliumRefused: true, wantDegraded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ep := newEP("shared", "team-a", func(ep *gmcv2.EgressProxy) { ep.Spec.EgressPolicyMode = tc.mode })
			builder := fake.NewClientBuilder().WithScheme(egressProxyTestScheme(t)).WithObjects(ep).WithStatusSubresource(ep)
			if tc.stored {
				open := buildEgressProxyCalicoNetworkPolicy(ep, nil)
				dropDomains(t, open)
				builder = builder.WithObjects(open)
			}
			authorize := func(ctx context.Context, w client.WithWatch, key client.ObjectKey) error {
				if !tc.checksFirst {
					u := &unstructured.Unstructured{}
					u.SetGroupVersionKind(calicoNetworkPolicyGVK)
					if err := w.Get(ctx, key, u); err != nil {
						return err
					}
				}
				return apierrors.NewForbidden(policies, key.Name, errors.New("user cannot get tier"))
			}
			c := builder.WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, w client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if isCalico(obj) {
						return authorize(ctx, w, key)
					}
					return w.Get(ctx, key, obj, opts...)
				},
				Delete: func(ctx context.Context, w client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if isCalico(obj) {
						if tc.otherErr != nil {
							return tc.otherErr
						}
						return authorize(ctx, w, client.ObjectKeyFromObject(obj))
					}
					if tc.ciliumRefused && obj.GetObjectKind().GroupVersionKind() == ciliumNetworkPolicyGVK {
						return apierrors.NewForbidden(schema.GroupResource{Group: "cilium.io", Resource: "ciliumnetworkpolicies"}, obj.GetName(), errors.New("no delete"))
					}
					return w.Delete(ctx, obj, opts...)
				},
			}).Build()
			r := &EgressProxyReconciler{Client: c, Scheme: c.Scheme(), IPCache: &IPRangeCache{}, ProxyImage: "proxy:test", FQDNBackend: tc.backend}
			key := client.ObjectKeyFromObject(ep)
			_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
			assert.Equal(t, tc.wantDegraded, err != nil, "reconcile error, got %v", err)

			var got gmcv2.EgressProxy
			require.NoError(t, c.Get(context.Background(), key, &got))
			degraded := meta.FindStatusCondition(got.Status.Conditions, gmcv2.ConditionDegraded)
			require.NotNil(t, degraded)
			assert.Equal(t, tc.wantDegraded, degraded.Status == metav1.ConditionTrue, "Degraded: %s", degraded.Message)
			if tc.wantNote {
				assert.Contains(t, degraded.Message, egressProxyFQDNPolicyName(ep), "a policy that may remain must be named")
			}
			if !tc.wantDegraded && !tc.wantNote {
				assert.Equal(t, "all child resources reconciled", degraded.Message)
			}
			assert.Equal(t, !tc.wantDegraded, meta.FindStatusCondition(got.Status.Conditions, gmcv2.ConditionEgressRulesStale) != nil,
				"the pool's other conditions are written when it is not Degraded")
		})
	}
}

// The message says a pool has no policy only when that is so.
func TestApplyFQDNPolicy_MessageSaysWhetherAPolicyRemains(t *testing.T) {
	refused := apierrors.NewBadRequest(`strict decoding error: unknown field "spec.egress[1].toFQDNs"`)
	for name, stored := range map[string]bool{"none stored": false, "an earlier one stored": true} {
		t.Run(name, func(t *testing.T) {
			ep := newEP("shared", "team-a", nil)
			b := fake.NewClientBuilder().WithScheme(egressProxyTestScheme(t)).WithObjects(ep)
			if stored {
				b = b.WithObjects(buildEgressProxyCiliumNetworkPolicy(ep, []string{"ghes.example.com"}))
			}
			c := b.WithInterceptorFuncs(interceptor.Funcs{
				Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error { return refused },
				Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
					return refused
				},
			}).Build()
			r := &EgressProxyReconciler{Client: c, Scheme: c.Scheme()}
			err := r.applyFQDNPolicy(context.Background(), ep, buildEgressProxyCiliumNetworkPolicy(ep, nil))
			require.ErrorIs(t, err, refused)
			if stored {
				assert.ErrorContains(t, err, "the policy it stored earlier stays in force")
				assert.NotContains(t, err.Error(), "GitHub egress is denied")
			} else {
				assert.ErrorContains(t, err, "GitHub egress is denied")
			}
		})
	}
}

// Every backend's write asks the server to refuse unknown fields, whether it creates
// or patches.
func TestApplyFQDNPolicy_WritesAreStrict(t *testing.T) {
	for name, build := range map[string]func(*gmcv2.EgressProxy, []string) *unstructured.Unstructured{
		"cilium": buildEgressProxyCiliumNetworkPolicy,
		"calico": buildEgressProxyCalicoNetworkPolicy,
		"gke":    buildEgressProxyGKEFQDNNetworkPolicy,
	} {
		t.Run(name, func(t *testing.T) {
			ep := newEP("shared", "team-a", nil)
			var created, patched []string
			c := fake.NewClientBuilder().WithScheme(egressProxyTestScheme(t)).WithObjects(ep).WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, w client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					created = append(created, (&client.CreateOptions{}).ApplyOptions(opts).FieldValidation)
					return w.Create(ctx, obj, opts...)
				},
				Patch: func(ctx context.Context, w client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					patched = append(patched, (&client.PatchOptions{}).ApplyOptions(opts).FieldValidation)
					return w.Patch(ctx, obj, patch, opts...)
				},
			}).Build()
			r := &EgressProxyReconciler{Client: c, Scheme: c.Scheme()}
			require.NoError(t, r.applyFQDNPolicy(context.Background(), ep, build(ep, nil)))
			require.NoError(t, r.applyFQDNPolicy(context.Background(), ep, build(ep, []string{"ghes.example.com"})))
			assert.Equal(t, []string{metav1.FieldValidationStrict}, created)
			assert.Equal(t, []string{metav1.FieldValidationStrict}, patched)
		})
	}
}

func TestCalicoEgressIsOpen(t *testing.T) {
	policy := func(rules ...interface{}) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]interface{}{"spec": map[string]interface{}{"egress": rules}}}
	}
	rule := func(action string, destination map[string]interface{}) map[string]interface{} {
		return map[string]interface{}{"action": action, "destination": destination}
	}
	ports := []interface{}{int64(443)}
	for _, tc := range []struct {
		name string
		rule map[string]interface{}
		want bool
	}{
		{"ports alone", rule("Allow", map[string]interface{}{"ports": ports}), true},
		{"no destination", map[string]interface{}{"action": "Allow"}, true},
		{"an empty domain list", rule("Allow", map[string]interface{}{"ports": ports, "domains": []interface{}{}}), true},
		{"an empty selector", rule("Allow", map[string]interface{}{"ports": ports, "selector": ""}), true},
		{"everything but some networks", rule("Allow", map[string]interface{}{"notNets": []interface{}{"10.0.0.0/8"}}), true},
		{"domains", rule("Allow", map[string]interface{}{"ports": ports, "domains": []interface{}{"github.com"}}), false},
		{"networks", rule("Allow", map[string]interface{}{"nets": []interface{}{"140.82.112.0/20"}}), false},
		{"a selector", rule("Allow", map[string]interface{}{"selector": "k8s-app == 'kube-dns'"}), false},
		{"a deny", rule("Deny", map[string]interface{}{"ports": ports}), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			filtered := rule("Allow", map[string]interface{}{"domains": []interface{}{"github.com"}})
			assert.Equal(t, tc.want, calicoEgressIsOpen(policy(filtered, tc.rule)))
		})
	}
	assert.False(t, calicoEgressIsOpen(policy()), "no egress rules admit nothing")
	assert.False(t, calicoEgressIsOpen(buildEgressProxyCalicoNetworkPolicy(newEP("shared", "team-a", nil), nil)),
		"the policy the GMC writes must not read as open")
}
