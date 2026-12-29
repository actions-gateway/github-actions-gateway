package v2

import (
	"context"
	"testing"

	agcv2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/actions-gateway/github-actions-gateway/gmc/internal/allowlist"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// runnerSetValidatorWith returns a validator whose reader is a fake client preloaded
// with the given objects, so the cross-object guards can be exercised without a live
// apiserver. Production wires mgr.GetAPIReader().
//
// Every kind the validator reads is registered, not only the RunnerSet: the
// label-uniqueness guard lists the gateways too and is fail-closed, so a
// scheme missing one fails every admission with a List error rather than
// exercising the check under test.
func runnerSetValidatorWith(t *testing.T, existing ...client.Object) *RunnerSetCustomValidator {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, agcv2.AddToScheme(scheme))
	return &RunnerSetCustomValidator{
		reader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(existing...).Build(),
	}
}

// scaleSetRS builds a RunnerSet with a single runnerLabel bound to
// the named gateway.
func scaleSetRS(name, namespace, gateway, label string) *agcv2.RunnerSet {
	return &agcv2.RunnerSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: agcv2.RunnerSetSpec{
			GatewayRef:   agcv2.ObjectRef{Name: gateway},
			RunnerLabels: []string{label},
		},
	}
}

// labelledRS builds a RunnerSet bound to the named gateway with the given labels.
func labelledRS(name, namespace, gateway string, labels ...string) *agcv2.RunnerSet {
	return &agcv2.RunnerSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: agcv2.RunnerSetSpec{
			GatewayRef:   agcv2.ObjectRef{Name: gateway},
			RunnerLabels: labels,
		},
	}
}

// TestRunnerSetWebhook_ProxyGitHubBypass covers the RunnerSet corner of the
// GitHub-bypass guard: a proxyRef naming an EgressProxy whose noProxyCIDRs exclude
// the gateway's GitHub host (a GHES host in particular) is rejected; missing referents admit
// (§H.7 — the arriving object's own admission closes the pair); a set with no
// proxyRef is never checked (the inherited defaultProxyRef pair is the gateway's own
// admission's job); and read errors fail closed.
func TestRunnerSetWebhook_ProxyGitHubBypass(t *testing.T) {
	ctx := context.Background()
	newRS := func(proxy string) *agcv2.RunnerSet {
		rs := labelledRS("rs", "team-a", "gw", "linux")
		if proxy != "" {
			rs.Spec.ProxyRef = &agcv2.ProxyObjectRef{Name: proxy}
		}
		return rs
	}

	t.Run("excluded gateway host rejected", func(t *testing.T) {
		gw := v2Gateway("team-a", "gw", "https://ghes.corp.example/my-org", "")
		ep := proxyWithNoProxy("team-a", "ep", "ghes.corp.example")
		v := &RunnerSetCustomValidator{reader: fakeReader(t, gw, ep)}
		_, err := v.ValidateCreate(ctx, newRS("ep"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "spec.proxyRef")
		assert.Contains(t, err.Error(), "ghes.corp.example")
		assert.Contains(t, err.Error(), "around the per-tenant egress proxy")

		_, err = v.ValidateUpdate(ctx, newRS(""), newRS("ep"))
		require.Error(t, err, "adding the proxyRef on update assembles the same pair")
	})

	t.Run("internal-only proxy admits", func(t *testing.T) {
		gw := v2Gateway("team-a", "gw", "https://ghes.corp.example/my-org", "")
		ep := proxyWithNoProxy("team-a", "ep", "10.0.0.0/8", "svc.cluster.local")
		v := &RunnerSetCustomValidator{reader: fakeReader(t, gw, ep)}
		_, err := v.ValidateCreate(ctx, newRS("ep"))
		require.NoError(t, err)
	})

	t.Run("missing gateway admits", func(t *testing.T) {
		ep := proxyWithNoProxy("team-a", "ep", "ghes.corp.example")
		v := &RunnerSetCustomValidator{reader: fakeReader(t, ep)}
		_, err := v.ValidateCreate(ctx, newRS("ep"))
		require.NoError(t, err)
	})

	t.Run("missing proxy admits", func(t *testing.T) {
		gw := v2Gateway("team-a", "gw", "https://ghes.corp.example/my-org", "")
		v := &RunnerSetCustomValidator{reader: fakeReader(t, gw)}
		_, err := v.ValidateCreate(ctx, newRS("ep"))
		require.NoError(t, err)
	})

	t.Run("no proxyRef is never checked", func(t *testing.T) {
		gw := v2Gateway("team-a", "gw", "https://ghes.corp.example/my-org", "ep")
		ep := proxyWithNoProxy("team-a", "ep", "ghes.corp.example")
		v := &RunnerSetCustomValidator{reader: fakeReader(t, gw, ep)}
		_, err := v.ValidateCreate(ctx, newRS(""))
		require.NoError(t, err, "the inherited defaultProxyRef pair is validated on the gateway, not the set")
	})

	t.Run("read error fails closed", func(t *testing.T) {
		v := &RunnerSetCustomValidator{reader: failingReader{}}
		_, err := v.ValidateCreate(ctx, newRS("ep"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot verify")
	})
}

// TestRunnerSetWebhook_ProxyGitHubBypassCrossNamespace asserts the set side reads
// the proxy its proxyRef resolves to, namespace included, judges the pair only where
// that proxy grants the set's namespace, and leaves a stored pair alone on update.
func TestRunnerSetWebhook_ProxyGitHubBypassCrossNamespace(t *testing.T) {
	ctx := context.Background()
	gw := v2Gateway("consumer", "gw", "https://ghes.corp.example/my-org", "")
	newRS := func() *agcv2.RunnerSet {
		rs := labelledRS("rs", "consumer", "gw", "linux")
		rs.Spec.ProxyRef = &agcv2.ProxyObjectRef{Name: "shared", Namespace: "provider"}
		return rs
	}
	bad := []string{"corp.example"}

	t.Run("granted shared proxy excluding the host rejects", func(t *testing.T) {
		local := proxyWithNoProxy("consumer", "shared", "10.0.0.0/8")
		v := &RunnerSetCustomValidator{reader: fakeReader(t, gw, sharedProxy(bad, "consumer"), local)}
		_, err := v.ValidateCreate(ctx, newRS())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "spec.proxyRef")
		assert.Contains(t, err.Error(), "ghes.corp.example")
	})

	t.Run("a same-named proxy in the set's namespace is not consulted", func(t *testing.T) {
		local := proxyWithNoProxy("consumer", "shared", bad...)
		v := &RunnerSetCustomValidator{reader: fakeReader(t, gw, sharedProxy(nil, "consumer"), local)}
		_, err := v.ValidateCreate(ctx, newRS())
		require.NoError(t, err)
	})

	t.Run("ungranted proxy is admitted unread", func(t *testing.T) {
		v := &RunnerSetCustomValidator{reader: fakeReader(t, gw, sharedProxy(bad))}
		_, err := v.ValidateCreate(ctx, newRS())
		require.NoError(t, err)
	})

	t.Run("update judges only a changed binding", func(t *testing.T) {
		v := &RunnerSetCustomValidator{reader: fakeReader(t, gw, sharedProxy(bad, "consumer"))}
		edited := newRS()
		edited.Spec.RunnerLabels = []string{"linux", "x64"}
		_, err := v.ValidateUpdate(ctx, newRS(), edited)
		require.NoError(t, err, "proxyRef and gatewayRef are as stored")

		unbound := newRS()
		unbound.Spec.ProxyRef = nil
		_, err = v.ValidateUpdate(ctx, unbound, newRS())
		require.Error(t, err, "adding the proxyRef binds a new pair")
	})
}

func TestRunnerSetWebhook_RejectsDuplicateScaleSetLabel(t *testing.T) {
	v := runnerSetValidatorWith(t, scaleSetRS("existing", "tenant", "gw", "linux"))
	_, err := v.ValidateCreate(context.Background(), scaleSetRS("newset", "tenant", "gw", "linux"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "linux")
	assert.Contains(t, err.Error(), "existing")
}

func TestRunnerSetWebhook_AllowsDistinctScaleSetLabels(t *testing.T) {
	v := runnerSetValidatorWith(t, scaleSetRS("existing", "tenant", "gw", "linux"))
	_, err := v.ValidateCreate(context.Background(), scaleSetRS("newset", "tenant", "gw", "windows"))
	require.NoError(t, err)
}

func TestRunnerSetWebhook_SameLabelDifferentGatewayIsAllowed(t *testing.T) {
	// Two gateways bound to DIFFERENT GitHub orgs register into different scale-set
	// namespaces, so the same label under each cannot collide. The distinct githubURLs
	// are what makes this safe — same-org gateways are rejected (below).
	v := &RunnerSetCustomValidator{reader: fakeReader(t,
		v2Gateway("tenant", "gw-a", "https://github.com/org-a", ""),
		v2Gateway("tenant", "gw-b", "https://github.com/org-b", ""),
		scaleSetRS("existing", "tenant", "gw-a", "linux"))}
	_, err := v.ValidateCreate(context.Background(), scaleSetRS("newset", "tenant", "gw-b", "linux"))
	require.NoError(t, err)
}

func TestRunnerSetWebhook_SameLabelDifferentNamespaceIsAllowed(t *testing.T) {
	// Different namespaces AND different GitHub orgs. The namespace alone does not
	// make this safe; the distinct orgs do.
	v := &RunnerSetCustomValidator{reader: fakeReader(t,
		v2Gateway("tenant-a", "gw", "https://github.com/org-a", ""),
		v2Gateway("tenant-b", "gw", "https://github.com/org-b", ""),
		scaleSetRS("existing", "tenant-a", "gw", "linux"))}
	_, err := v.ValidateCreate(context.Background(), scaleSetRS("newset", "tenant-b", "gw", "linux"))
	require.NoError(t, err)
}

// TestRunnerSetWebhook_ScaleSetLabelScope covers the label-uniqueness guard: a
// scale set is adopted BY NAME against the Actions service the gateway's githubURL
// reaches, so the uniqueness boundary is that GitHub scope and not the namespace.
// Two tenants under one org claiming one first runnerLabel would drive a single
// scale set, each AGC acquiring the other's jobs.
func TestRunnerSetWebhook_ScaleSetLabelScope(t *testing.T) {
	ctx := context.Background()

	t.Run("one org across two namespaces is rejected", func(t *testing.T) {
		v := &RunnerSetCustomValidator{reader: fakeReader(t,
			v2Gateway("tenant-a", "gw-a", "https://github.com/acme", ""),
			v2Gateway("tenant-b", "gw-b", "https://github.com/acme", ""),
			scaleSetRS("existing", "tenant-a", "gw-a", "linux"))}
		_, err := v.ValidateCreate(ctx, scaleSetRS("newset", "tenant-b", "gw-b", "linux"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "linux")
		assert.Contains(t, err.Error(), "github.com/acme")
	})

	t.Run("cross-namespace rejection does not name the holder", func(t *testing.T) {
		// The RunnerSet is tenant-authored, so the message must not disclose another
		// tenant's namespace or object; logRejection keeps the detail for the admin.
		v := &RunnerSetCustomValidator{reader: fakeReader(t,
			v2Gateway("tenant-a", "gw-a", "https://github.com/acme", ""),
			v2Gateway("tenant-b", "gw-b", "https://github.com/acme", ""),
			scaleSetRS("secret-set", "tenant-a", "gw-a", "linux"))}
		_, err := v.ValidateCreate(ctx, scaleSetRS("newset", "tenant-b", "gw-b", "linux"))
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "secret-set")
		assert.NotContains(t, err.Error(), "tenant-a")
	})

	t.Run("same-namespace rejection still names the holder", func(t *testing.T) {
		// The tenant owns both objects, so naming the sibling leaks nothing and is
		// what makes the rejection actionable.
		v := &RunnerSetCustomValidator{reader: fakeReader(t,
			v2Gateway("tenant", "gw-a", "https://github.com/acme", ""),
			v2Gateway("tenant", "gw-b", "https://github.com/acme", ""),
			scaleSetRS("sibling", "tenant", "gw-a", "linux"))}
		_, err := v.ValidateCreate(ctx, scaleSetRS("newset", "tenant", "gw-b", "linux"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "sibling")
	})

	t.Run("org casing and trailing slash are one scope", func(t *testing.T) {
		// GitHub owner names are case-insensitive, so these reach one Actions service.
		v := &RunnerSetCustomValidator{reader: fakeReader(t,
			v2Gateway("tenant-a", "gw-a", "https://github.com/Acme", ""),
			v2Gateway("tenant-b", "gw-b", "https://GitHub.com/acme/", ""),
			scaleSetRS("existing", "tenant-a", "gw-a", "linux"))}
		_, err := v.ValidateCreate(ctx, scaleSetRS("newset", "tenant-b", "gw-b", "linux"))
		require.Error(t, err)
	})

	t.Run("a public GitHub alias is the same scope", func(t *testing.T) {
		// The AGC addresses www.github.com and api.github.com as public GitHub, so a
		// claim under either spelling lands in github.com's scale-set namespace.
		for _, alias := range []string{"https://www.github.com/acme", "https://api.github.com/acme"} {
			v := &RunnerSetCustomValidator{reader: fakeReader(t,
				v2Gateway("tenant-a", "gw-a", "https://github.com/acme", ""),
				v2Gateway("tenant-b", "gw-b", alias, ""),
				scaleSetRS("existing", "tenant-a", "gw-a", "linux"))}
			_, err := v.ValidateCreate(ctx, scaleSetRS("newset", "tenant-b", "gw-b", "linux"))
			require.Error(t, err, alias)
			assert.Contains(t, err.Error(), `"github.com/acme"`, "the message names the scope the claim lands in")
		}
	})

	t.Run("a stored alias pair stays editable until a claim changes", func(t *testing.T) {
		// Both sets were stored before the fold. An edit that keeps the first label
		// and the gateway cannot create the collision, so neither tenant is locked out
		// of its own set by the other's spelling; the reconciler reports the pair.
		held := scaleSetRS("held", "tenant-a", "gw-a", "linux")
		alias := scaleSetRS("alias", "tenant-b", "gw-b", "linux")
		v := &RunnerSetCustomValidator{reader: fakeReader(t,
			v2Gateway("tenant-a", "gw-a", "https://github.com/acme", ""),
			v2Gateway("tenant-b", "gw-b", "https://www.github.com/acme", ""),
			held, alias)}

		for _, stored := range []*agcv2.RunnerSet{held, alias} {
			edited := stored.DeepCopy()
			edited.Spec.RunnerLabels = append(edited.Spec.RunnerLabels, "extra")
			_, err := v.ValidateUpdate(ctx, stored, edited)
			require.NoError(t, err, "%s: an edit that leaves the claim alone is admitted", stored.Name)
		}

		// Delete and re-create, which a restore from backup is, makes a new claim.
		_, err := v.ValidateCreate(ctx, scaleSetRS("alias", "tenant-b", "gw-b", "linux"))
		require.Error(t, err)

		// So does moving another set onto the shared name.
		other := scaleSetRS("other", "tenant-b", "gw-b", "windows")
		v = &RunnerSetCustomValidator{reader: fakeReader(t,
			v2Gateway("tenant-a", "gw-a", "https://github.com/acme", ""),
			v2Gateway("tenant-b", "gw-b", "https://www.github.com/acme", ""),
			held, other)}
		_, err = v.ValidateUpdate(ctx, other, scaleSetRS("other", "tenant-b", "gw-b", "linux"))
		require.Error(t, err)
	})

	t.Run("an unchanged claim on one spelling is still rejected", func(t *testing.T) {
		// The as-written comparison passes only what the alias fold added: a pair on
		// one spelling was rejected on every update before the fold and still is.
		self := scaleSetRS("self", "tenant-b", "gw-b", "linux")
		v := &RunnerSetCustomValidator{reader: fakeReader(t,
			v2Gateway("tenant-a", "gw-a", "https://github.com/acme", ""),
			v2Gateway("tenant-b", "gw-b", "https://github.com/acme", ""),
			scaleSetRS("existing", "tenant-a", "gw-a", "linux"), self)}
		edited := self.DeepCopy()
		edited.Spec.RunnerLabels = append(edited.Spec.RunnerLabels, "extra")
		_, err := v.ValidateUpdate(ctx, self, edited)
		require.Error(t, err)
	})

	t.Run("a repo scope is distinct from its org scope", func(t *testing.T) {
		// An org-level and a repo-level registration are separate config URLs, so
		// their scale-set names do not share a namespace.
		v := &RunnerSetCustomValidator{reader: fakeReader(t,
			v2Gateway("tenant-a", "gw-a", "https://github.com/acme", ""),
			v2Gateway("tenant-b", "gw-b", "https://github.com/acme/repo", ""),
			scaleSetRS("existing", "tenant-a", "gw-a", "linux"))}
		_, err := v.ValidateCreate(ctx, scaleSetRS("newset", "tenant-b", "gw-b", "linux"))
		require.NoError(t, err)
	})

	t.Run("distinct labels in one scope admit", func(t *testing.T) {
		v := &RunnerSetCustomValidator{reader: fakeReader(t,
			v2Gateway("tenant-a", "gw-a", "https://github.com/acme", ""),
			v2Gateway("tenant-b", "gw-b", "https://github.com/acme", ""),
			scaleSetRS("existing", "tenant-a", "gw-a", "linux"))}
		_, err := v.ValidateCreate(ctx, scaleSetRS("newset", "tenant-b", "gw-b", "windows"))
		require.NoError(t, err)
	})

	t.Run("update onto a cross-namespace collision is rejected", func(t *testing.T) {
		self := scaleSetRS("self", "tenant-b", "gw-b", "windows")
		v := &RunnerSetCustomValidator{reader: fakeReader(t,
			v2Gateway("tenant-a", "gw-a", "https://github.com/acme", ""),
			v2Gateway("tenant-b", "gw-b", "https://github.com/acme", ""),
			scaleSetRS("existing", "tenant-a", "gw-a", "linux"), self)}
		_, err := v.ValidateUpdate(ctx, self, scaleSetRS("self", "tenant-b", "gw-b", "linux"))
		require.Error(t, err)
	})

	t.Run("a set whose gateway is not applied admits", func(t *testing.T) {
		// §H.7: with no resolvable scope there is no pair to conflict. The arriving
		// gateway is what closes this gap (TestV2ActionsGatewayWebhook_ScaleSetLabelScope).
		v := &RunnerSetCustomValidator{reader: fakeReader(t,
			v2Gateway("tenant-a", "gw-a", "https://github.com/acme", ""),
			scaleSetRS("existing", "tenant-a", "gw-a", "linux"))}
		_, err := v.ValidateCreate(ctx, scaleSetRS("newset", "tenant-b", "gw-b", "linux"))
		require.NoError(t, err)
	})

	t.Run("read error fails closed", func(t *testing.T) {
		v := &RunnerSetCustomValidator{reader: failingReader{}}
		_, err := v.ValidateCreate(ctx, scaleSetRS("newset", "tenant", "gw", "linux"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot verify ScaleSet runnerLabel uniqueness")
	})
}

func TestRunnerSetWebhook_UpdateOntoCollidingLabelIsRejected(t *testing.T) {
	// The set already exists under a distinct label; an update that moves it onto a
	// sibling's label is rejected: labels are mutable.
	sibling := scaleSetRS("sibling", "tenant", "gw", "linux")
	self := scaleSetRS("self", "tenant", "gw", "windows")
	v := runnerSetValidatorWith(t, sibling, self)

	moved := scaleSetRS("self", "tenant", "gw", "linux")
	_, err := v.ValidateUpdate(context.Background(), self, moved)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "sibling")
}

func TestRunnerSetWebhook_UpdateSelfNoOpIsAllowed(t *testing.T) {
	// An update that does not change the label must not self-collide with the set's
	// own persisted copy in the list.
	self := scaleSetRS("self", "tenant", "gw", "linux")
	v := runnerSetValidatorWith(t, self)
	_, err := v.ValidateUpdate(context.Background(), self, scaleSetRS("self", "tenant", "gw", "linux"))
	require.NoError(t, err)
}

func TestRunnerSetWebhook_NilReaderSkips(t *testing.T) {
	// The direct-construction path (no reader) is a no-op — production always wires one.
	v := &RunnerSetCustomValidator{}
	_, err := v.ValidateCreate(context.Background(), scaleSetRS("newset", "tenant", "gw", "linux"))
	require.NoError(t, err)
}

// tieredRS builds a RunnerSet whose priorityTiers name the given classes.
func tieredRS(name string, classes ...string) *agcv2.RunnerSet {
	rs := labelledRS(name, "tenant", "gw", "linux")
	for i, c := range classes {
		rs.Spec.PriorityTiers = append(rs.Spec.PriorityTiers, agcv2.PriorityTier{
			PriorityClassName: c,
			Threshold:         int32(10 * (i + 1)),
		})
	}
	return rs
}

func TestRunnerSetWebhook_NilAllowlistRejectsAnyTierClass(t *testing.T) {
	// The secure default: no allowlist wired forbids every named class — including
	// the zero-setup escalation Kubernetes ships in every cluster.
	v := &RunnerSetCustomValidator{}
	_, err := v.ValidateCreate(context.Background(), tieredRS("newset", "system-cluster-critical"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "priorityTiers[0]")
	assert.Contains(t, err.Error(), "system-cluster-critical")
}

func TestRunnerSetWebhook_AllowsAllowlistedTierClasses(t *testing.T) {
	v := &RunnerSetCustomValidator{PriorityClasses: allowlist.New([]string{"runner-standard", "runner-bursty"})}
	_, err := v.ValidateCreate(context.Background(), tieredRS("newset", "runner-standard", "runner-bursty"))
	require.NoError(t, err)
}

func TestRunnerSetWebhook_RejectsOffAllowlistTierClass(t *testing.T) {
	// The second tier is off-allowlist; the rejection names the offending index.
	v := &RunnerSetCustomValidator{PriorityClasses: allowlist.New([]string{"runner-standard"})}
	_, err := v.ValidateCreate(context.Background(), tieredRS("newset", "runner-standard", "system-cluster-critical"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "priorityTiers[1]")
	assert.Contains(t, err.Error(), "system-cluster-critical")
	assert.Contains(t, err.Error(), "PriorityClassAllowlist")
	assert.NotContains(t, err.Error(), "ConfigMap")
}

func TestRunnerSetWebhook_RejectsEmptyTierClassName(t *testing.T) {
	// A tier's priorityClassName is required — unlike podTemplate.spec, the empty
	// string is a misconfiguration, not "unset", so it is off-allowlist too.
	v := &RunnerSetCustomValidator{PriorityClasses: allowlist.New([]string{"runner-standard"})}
	_, err := v.ValidateCreate(context.Background(), tieredRS("newset", ""))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "priorityTiers[0]")
}

func TestRunnerSetWebhook_UpdateCannotSmuggleTierClass(t *testing.T) {
	// An existing (possibly pre-gate) RunnerSet cannot be edited onto an
	// off-allowlist class.
	v := &RunnerSetCustomValidator{PriorityClasses: allowlist.New([]string{"runner-standard"})}
	old := tieredRS("self", "runner-standard")
	_, err := v.ValidateUpdate(context.Background(), old, tieredRS("self", "system-cluster-critical"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "priorityTiers[0]")
}

// TestRunnerSetWebhook_DeletionOnlyUpdateExemption covers the deletion-only exemption: the
// AGC's finalizer-removal write on a deleting RunnerSet naming a since-removed
// class must be admitted, or teardown wedges. Only deletion-only writes
// are exempt — live objects and spec changes on deleting ones stay denied.
func TestRunnerSetWebhook_DeletionOnlyUpdateExemption(t *testing.T) {
	v := &RunnerSetCustomValidator{PriorityClasses: allowlist.New([]string{"runner-standard"})}
	now := metav1.Now()

	deleting := func(finalizers ...string) *agcv2.RunnerSet {
		rs := tieredRS("self", "removed-class")
		rs.DeletionTimestamp = &now
		rs.Finalizers = finalizers
		return rs
	}

	t.Run("finalizer removal on a deleting set is admitted", func(t *testing.T) {
		_, err := v.ValidateUpdate(context.Background(),
			deleting("actions-gateway.com/agentpool-cleanup"), deleting())
		require.NoError(t, err)
	})

	t.Run("the same write on a live set is still denied", func(t *testing.T) {
		old := tieredRS("self", "removed-class")
		old.Finalizers = []string{"actions-gateway.com/agentpool-cleanup"}
		_, err := v.ValidateUpdate(context.Background(), old, tieredRS("self", "removed-class"))
		require.Error(t, err, "live objects keep the stored-object re-validation")
	})

	t.Run("a spec change on a deleting set is still denied", func(t *testing.T) {
		changed := deleting()
		changed.Spec.RunnerLabels = append(changed.Spec.RunnerLabels, "extra")
		_, err := v.ValidateUpdate(context.Background(), deleting("actions-gateway.com/agentpool-cleanup"), changed)
		require.Error(t, err, "the exemption must not admit spec changes on a deleting object")
	})

	t.Run("a drain-timeout change on a deleting set is admitted", func(t *testing.T) {
		changed := deleting("actions-gateway.com/agentpool-cleanup")
		changed.Spec.ScaleSetDrainTimeout = &metav1.Duration{}
		_, err := v.ValidateUpdate(context.Background(), deleting("actions-gateway.com/agentpool-cleanup"), changed)
		require.NoError(t, err)

		changed.Spec.ScaleSetDrainTimeout, changed.Spec.ScaleSetDrainTimeoutAction = nil, agcv2.ScaleSetDrainTimeoutCancel
		_, err = v.ValidateUpdate(context.Background(), deleting("actions-gateway.com/agentpool-cleanup"), changed)
		require.NoError(t, err)

		changed.Spec.RunnerLabels = append(changed.Spec.RunnerLabels, "extra")
		_, err = v.ValidateUpdate(context.Background(), deleting("actions-gateway.com/agentpool-cleanup"), changed)
		require.Error(t, err, "it must not carry another change through")
	})

	t.Run("a drain-timeout change on a live set is still judged", func(t *testing.T) {
		changed := tieredRS("self", "removed-class")
		changed.Spec.ScaleSetDrainTimeout = &metav1.Duration{}
		_, err := v.ValidateUpdate(context.Background(), tieredRS("self", "removed-class"), changed)
		require.Error(t, err)
	})
}

func TestRunnerSetWebhook_SameNameAcrossNamespacesInOneScope(t *testing.T) {
	v := runnerSetValidatorWith(t,
		v2Gateway("team-a", "gw", "https://github.com/acme", ""),
		v2Gateway("team-b", "gw", "https://github.com/acme", ""),
		scaleSetRS("build", "team-a", "gw", "linux-a"),
	)

	_, err := v.ValidateCreate(context.Background(), scaleSetRS("build", "team-b", "gw", "linux-b"))
	require.NoError(t, err, "a set's name is not unique per GitHub scope; only its first label is")

	_, err = v.ValidateCreate(context.Background(), scaleSetRS("build", "team-b", "gw", "linux-a"))
	require.ErrorContains(t, err, `"linux-a"`)
}

func TestRunnerSetWebhook_NoTiersNeedsNoAllowlist(t *testing.T) {
	// A RunnerSet with no priorityTiers is admitted under the secure default — the
	// gate must not forbid ordinary, unprioritized runner sets.
	v := &RunnerSetCustomValidator{}
	_, err := v.ValidateCreate(context.Background(), labelledRS("newset", "tenant", "gw", "linux"))
	require.NoError(t, err)
}
