package controller

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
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
