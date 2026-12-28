package scalesetscope

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/actions-gateway/github-actions-gateway/api/scalesetrecord"
	agcv2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/actions-gateway/github-actions-gateway/githubapp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// fakeReader returns a client.Reader preloaded with the given objects.
func fakeReader(t *testing.T, objs ...client.Object) client.Reader {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, agcv2.AddToScheme(scheme))
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
}

// failingReader errors every read, for the caller-defined error paths.
type failingReader struct{ client.Reader }

func (failingReader) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return errors.New("apiserver unavailable")
}

func gateway(namespace, name, gitHubURL string) *agcv2.ActionsGateway {
	return &agcv2.ActionsGateway{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec:       agcv2.ActionsGatewaySpec{GitHubURL: gitHubURL},
	}
}

func scaleSetRS(name, namespace, gw, label string) *agcv2.RunnerSet {
	return &agcv2.RunnerSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: agcv2.RunnerSetSpec{
			GatewayRef:   agcv2.ObjectRef{Name: gw},
			RunnerLabels: []string{label},
		},
	}
}

// TestGitHubScope_AliasesMatchDeriveAPIBaseURL holds the fold to the hosts the AGC
// actually treats as public GitHub. A host DeriveAPIBaseURL starts collapsing without a
// matching entry here would split one org into two scopes again.
func TestGitHubScope_AliasesMatchDeriveAPIBaseURL(t *testing.T) {
	public := githubapp.DeriveAPIBaseURL("https://" + scalesetrecord.PublicGitHubHost + "/acme")
	for _, host := range scalesetrecord.PublicGitHubAliases {
		assert.Equal(t, public, githubapp.DeriveAPIBaseURL("https://"+host+"/acme"),
			"%s folds to %s, so the AGC must address it as public GitHub", host, scalesetrecord.PublicGitHubHost)
	}
	// The guard may be coarser than the AGC, never finer: a host the AGC addresses as
	// public GitHub must share public GitHub's scope.
	for _, host := range []string{"www.github.com", "api.github.com", "uploads.github.com", "github.com.", "gist.github.com"} {
		addressedAsPublic := githubapp.DeriveAPIBaseURL("https://"+host+"/acme") == public
		folded := GitHubScope("https://"+host+"/acme") == GitHubScope("https://"+scalesetrecord.PublicGitHubHost+"/acme")
		if addressedAsPublic {
			assert.True(t, folded, "%s is addressed as public GitHub, so it must share its scope", host)
		}
	}
	for _, host := range []string{"uploads.github.com", "gist.github.com"} {
		assert.NotEqual(t, GitHubScope("https://"+scalesetrecord.PublicGitHubHost+"/acme"), GitHubScope("https://"+host+"/acme"),
			"%s is not public GitHub's API host and keeps its own scope", host)
	}
}

// TestClaimCollidesAsWritten pins the narrower test an unchanged claim is held to: a
// pair split only by a public GitHub alias collides for a new claim and not for one an
// update leaves alone, while a pair on one spelling collides either way.
func TestClaimCollidesAsWritten(t *testing.T) {
	claim := func(ns, url string) Claim {
		return Claim{
			Namespace: ns, Name: "set", GatewayRef: "gw", Label: "linux",
			Scope: GitHubScope(url), ScopeAsWritten: GitHubScopeAsWritten(url),
		}
	}
	plain := claim("tenant-a", "https://github.com/acme")
	alias := claim("tenant-b", "https://www.github.com/acme")
	same := claim("tenant-c", "https://github.com/acme")

	assert.True(t, plain.CollidesWith(alias), "the fold makes the alias pair one scope")
	assert.False(t, plain.CollidesAsWritten(alias), "as written they are two")
	assert.True(t, plain.CollidesWith(same))
	assert.True(t, plain.CollidesAsWritten(same), "one spelling collides under either test")

	sibling := plain
	sibling.Name = "other"
	assert.True(t, plain.CollidesAsWritten(sibling), "the same gateway is one scope whatever it resolves to")
}

// TestClaimCollidesWith pins the two shapes that mean one scale set: the same gateway
// object (whose scope is shared whatever it resolves to, so this holds before the
// gateway is applied) and the same resolved GitHub scope across namespaces.
func TestClaimCollidesWith(t *testing.T) {
	claim := func(ns, name, gw, label, scope string) Claim {
		return Claim{Namespace: ns, Name: name, GatewayRef: gw, Label: label, Scope: scope}
	}
	const acme = "github.com/acme"

	t.Run("same gateway, no resolvable scope", func(t *testing.T) {
		a := claim("tenant", "a", "gw", "linux", "")
		b := claim("tenant", "b", "gw", "linux", "")
		assert.True(t, a.CollidesWith(b))
	})

	t.Run("same scope, different namespaces", func(t *testing.T) {
		a := claim("tenant-a", "a", "gw-a", "linux", acme)
		b := claim("tenant-b", "b", "gw-b", "linux", acme)
		assert.True(t, a.CollidesWith(b))
	})

	t.Run("different labels never collide", func(t *testing.T) {
		a := claim("tenant-a", "a", "gw-a", "linux", acme)
		b := claim("tenant-b", "b", "gw-b", "windows", acme)
		assert.False(t, a.CollidesWith(b))
	})

	t.Run("labels differing only by case are distinct names", func(t *testing.T) {
		// The AGC refuses to adopt a set whose name differs from its own only by case
		// (scaleset.Client.GetRunnerScaleSetByName), so the pair can never drive one
		// scale set; which of them a runs-on reaches is the runner group's question,
		// as it is for any overlapping label.
		a := claim("tenant-a", "a", "gw-a", "ci", acme)
		b := claim("tenant-b", "b", "gw-b", "CI", acme)
		assert.False(t, a.CollidesWith(b))
	})

	t.Run("different scopes do not collide", func(t *testing.T) {
		a := claim("tenant-a", "a", "gw-a", "linux", acme)
		b := claim("tenant-b", "b", "gw-b", "linux", "github.com/other")
		assert.False(t, a.CollidesWith(b))
	})

	t.Run("unresolvable scopes do not match each other", func(t *testing.T) {
		// An empty key means "unknown", not "the same unknown" — two sets under
		// different unapplied gateways must not be treated as one scope.
		a := claim("tenant-a", "a", "gw-a", "linux", "")
		b := claim("tenant-b", "b", "gw-b", "linux", "")
		assert.False(t, a.CollidesWith(b))
	})

	t.Run("same gateway name in another namespace is a different gateway", func(t *testing.T) {
		a := claim("tenant-a", "a", "gw", "linux", "")
		b := claim("tenant-b", "b", "gw", "linux", "")
		assert.False(t, a.CollidesWith(b), "gatewayRef is same-namespace only")
	})
}

// TestOf checks the inventory attributes scopes through gatewayRef, skips claims it
// cannot place (§H.7), and lets a pending gateway place its own referrers during that
// gateway's admission.
func TestOf(t *testing.T) {
	ctx := context.Background()

	t.Run("unresolvable gateways", func(t *testing.T) {
		inv, err := Of(ctx, fakeReader(t,
			gateway("tenant-a", "gw-a", "https://github.com/acme"),
			scaleSetRS("scaled", "tenant-a", "gw-a", "linux"),
			scaleSetRS("orphan", "tenant-b", "gw-missing", "linux"),
		), nil)
		require.NoError(t, err)

		byName := map[string]Claim{}
		for _, c := range inv.Claims {
			byName[c.Name] = c
		}
		require.Len(t, inv.Claims, 2)
		assert.Equal(t, "github.com/acme", byName["scaled"].Scope)
		assert.Empty(t, byName["orphan"].Scope, "an unapplied gateway resolves no scope")
	})

	t.Run("an alias gateway carries both keys", func(t *testing.T) {
		inv, err := Of(ctx, fakeReader(t,
			gateway("tenant-a", "gw-a", "https://www.github.com/acme"),
			scaleSetRS("scaled", "tenant-a", "gw-a", "linux"),
		), nil)
		require.NoError(t, err)
		require.Len(t, inv.Claims, 1)
		assert.Equal(t, "github.com/acme", inv.Claims[0].Scope)
		assert.Equal(t, "www.github.com/acme", inv.Claims[0].ScopeAsWritten)
		assert.Equal(t, "www.github.com/acme", inv.ScopeAsWrittenOf("tenant-a", "gw-a"))
	})

	t.Run("pending gateway places its own referrers", func(t *testing.T) {
		reader := fakeReader(t, scaleSetRS("waiting", "tenant-b", "gw-b", "linux"))
		inv, err := Of(ctx, reader, &PendingGateway{
			Key:       client.ObjectKey{Namespace: "tenant-b", Name: "gw-b"},
			GitHubURL: "https://api.github.com/acme",
		})
		require.NoError(t, err)
		require.Len(t, inv.Claims, 1)
		assert.Equal(t, "github.com/acme", inv.Claims[0].Scope)
		assert.Equal(t, "api.github.com/acme", inv.Claims[0].ScopeAsWritten)
		assert.Equal(t, "github.com/acme", inv.ScopeOf("tenant-b", "gw-b"))
	})

	t.Run("read error propagates", func(t *testing.T) {
		_, err := Of(ctx, failingReader{}, nil)
		require.Error(t, err)
	})
}

// TestHeldAgainst: a name in a set's status is refused to another gateway in the same
// GitHub scope for as long as its entry is held, whoever stopped running meanwhile.
func TestHeldAgainst(t *testing.T) {
	const acme = "https://github.com/acme"
	in := func(d time.Duration) *metav1.Time { m := metav1.NewTime(time.Now().Add(d)); return &m }
	holder := func(rec agcv2.ScaleSetRecord) client.Object {
		rs := scaleSetRS("holder", "tenant-a", "gw-a", "ci-large")
		rs.UID = "rs"
		rec.Name, rec.RunnerSetUID = "ci", "rs"
		if rec.GitHubURL == "" {
			rec.GitHubURL = acme
		}
		rs.Status.ScaleSets = []agcv2.ScaleSetRecord{rec}
		return rs
	}
	gwA := gateway("tenant-a", "gw-a", acme)
	gwA.UID = "gw"
	taker := Claim{Namespace: "tenant-b", Name: "taker", GatewayRef: "gw-b", Label: "ci", Scope: "github.com/acme"}
	with := func(mut func(*Claim)) Claim { c := taker; mut(&c); return c }

	for name, tc := range map[string]struct {
		objs  []client.Object
		claim Claim
		want  bool
	}{
		"renamed while no AGC ran": {
			[]client.Object{gwA, holder(agcv2.ScaleSetRecord{GatewayUID: "gw"})}, taker, true},
		"retiring": {
			[]client.Object{gwA, holder(agcv2.ScaleSetRecord{GatewayUID: "gw", RetiringSince: in(-time.Hour), Deadline: in(time.Hour)})}, taker, true},
		"retiring, gateway deleted": {
			[]client.Object{holder(agcv2.ScaleSetRecord{GatewayUID: "gw", RetiringSince: in(-time.Hour), Deadline: in(time.Hour)})}, taker, true},
		"past the deadline, not lapsed": {
			[]client.Object{gwA, holder(agcv2.ScaleSetRecord{GatewayUID: "gw", RetiringSince: in(-time.Hour), Deadline: in(-14 * time.Minute)})}, taker, true},
		"lapsed": {
			[]client.Object{gwA, holder(agcv2.ScaleSetRecord{GatewayUID: "gw", RetiringSince: in(-time.Hour), Deadline: in(-16 * time.Minute)})}, taker, false},
		"live name, gateway deleted": {
			[]client.Object{holder(agcv2.ScaleSetRecord{GatewayUID: "gw"})}, taker, false},
		"another spelling of the organization": {
			[]client.Object{gwA, holder(agcv2.ScaleSetRecord{GatewayUID: "gw", GitHubURL: "https://github.com/Acme/"})}, taker, true},
		"another organization": {
			[]client.Object{gwA, holder(agcv2.ScaleSetRecord{GatewayUID: "gw"})},
			with(func(c *Claim) { c.Scope = "github.com/other" }), false},
		"another set of the same gateway": {
			[]client.Object{gwA, holder(agcv2.ScaleSetRecord{GatewayUID: "gw"})},
			with(func(c *Claim) { c.Namespace, c.GatewayRef = "tenant-a", "gw-a" }), false},
		"another gateway in the same namespace": {
			[]client.Object{gwA, holder(agcv2.ScaleSetRecord{GatewayUID: "gw"})},
			with(func(c *Claim) { c.Namespace = "tenant-a" }), true},
		"the set itself, moved to another gateway": {
			[]client.Object{gwA, holder(agcv2.ScaleSetRecord{GatewayUID: "gw"})},
			with(func(c *Claim) { c.Namespace, c.Name = "tenant-a", "holder" }), false},
	} {
		t.Run(name, func(t *testing.T) {
			inv, err := Of(context.Background(), fakeReader(t, tc.objs...), nil)
			require.NoError(t, err)
			_, held := inv.HeldAgainst(tc.claim)
			assert.Equal(t, tc.want, held)
		})
	}
}

// A set being deleted gives its name to another set of its own gateway, and to nobody
// else while it is stored.
func TestClaimCollidesWith_DeletingSet(t *testing.T) {
	deleting := Claim{Namespace: "a", Name: "old", GatewayRef: "gw", Label: "ci", Scope: "github.com/acme", ScopeAsWritten: "github.com/acme", Deleting: true}
	sibling := deleting
	sibling.Name, sibling.Deleting = "new", false
	stranger := sibling
	stranger.Namespace = "b"
	assert.False(t, sibling.CollidesWith(deleting))
	assert.False(t, deleting.CollidesWith(sibling))
	assert.True(t, stranger.CollidesWith(deleting))
}
