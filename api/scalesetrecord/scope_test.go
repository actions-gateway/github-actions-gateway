package scalesetrecord

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGitHubScope pins the normalization that decides whether two gateways share a
// scale-set namespace at GitHub. Owner and repo names are case-insensitive
// there, so casing and a trailing slash must not split one scope into two — that
// direction of error would admit the collision the guard exists to reject.
func TestGitHubScope(t *testing.T) {
	same := []struct {
		name string
		urls []string
	}{
		{"casing and trailing slash", []string{
			"https://github.com/acme", "https://github.com/Acme", "https://GitHub.com/ACME/",
		}},
		{"port is dropped, erring toward one scope", []string{
			"https://ghes.corp.example/my-org", "https://ghes.corp.example:8443/my-org",
		}},
		{"repo path casing", []string{
			"https://github.com/acme/Repo", "https://github.com/Acme/repo",
		}},
		// The AGC addresses all three hosts as public GitHub, so a scope keyed on the
		// spelling would let two tenants claim one name in one org.
		{"public GitHub aliases", []string{
			"https://github.com/acme", "https://www.github.com/acme", "https://api.github.com/acme",
			"https://WWW.GitHub.com/Acme/", "https://api.github.com:443/acme",
		}},
		// One DNS name, so one scope, for public GitHub and for an appliance.
		{"a trailing dot on the host", []string{
			"https://github.com/acme", "https://github.com./acme", "https://www.github.com./acme",
		}},
		{"a trailing dot on an appliance host", []string{
			"https://ghes.corp.example/my-org", "https://ghes.corp.example./my-org",
		}},
	}
	for _, tc := range same {
		t.Run(tc.name, func(t *testing.T) {
			want := GitHubScope(tc.urls[0])
			require.NotEmpty(t, want)
			for _, u := range tc.urls[1:] {
				assert.Equal(t, want, GitHubScope(u), "%q must share a scope with %q", u, tc.urls[0])
			}
		})
	}

	t.Run("distinct scopes stay distinct", func(t *testing.T) {
		distinct := []string{
			"https://github.com/acme",
			"https://github.com/acme-corp",
			"https://github.com/acme/repo",
			"https://ghes.corp.example/acme",
			// Only the exact alias hosts fold: a GHES appliance under a www or api
			// label is its own Actions service.
			"https://www.ghes.corp.example/acme",
			"https://api.ghes.corp.example/acme",
			"https://www.github.com.corp.example/acme",
		}
		seen := map[string]string{}
		for _, u := range distinct {
			s := GitHubScope(u)
			require.NotEmpty(t, s)
			if prev, dup := seen[s]; dup {
				t.Fatalf("%q and %q collapsed to one scope %q", prev, u, s)
			}
			seen[s] = u
		}
	})

	t.Run("unusable URLs yield no scope", func(t *testing.T) {
		// validation.GitHubURL rejects these at the gateway's own admission; an empty
		// key makes them unresolvable rather than a wildcard that matches everything.
		for _, u := range []string{"", "https://github.com", "https://github.com/", "not a url", "://"} {
			assert.Empty(t, GitHubScope(u), "%q must not yield a scope key", u)
		}
	})
}

func TestPublicGitHubAlias(t *testing.T) {
	for _, host := range []string{"www.github.com", "api.github.com", "WWW.GitHub.com"} {
		assert.True(t, PublicGitHubAlias(host), host)
	}
	// github.com is the name the aliases fold to, not an alias, and a host that only
	// contains one is somebody else's.
	for _, host := range []string{"github.com", "www.github.com.evil.example", "ghes.example.com", ""} {
		assert.False(t, PublicGitHubAlias(host), host)
	}
}

// TestGitHubScopeAsWritten pins the key an unchanged claim is compared by: every
// normalization GitHubScope applies except the alias fold and the trailing-dot drop.
func TestGitHubScopeAsWritten(t *testing.T) {
	assert.NotEqual(t, GitHubScopeAsWritten("https://github.com/acme"), GitHubScopeAsWritten("https://github.com./acme"))
	assert.Equal(t, "www.github.com/acme", GitHubScopeAsWritten("https://WWW.GitHub.com:443/Acme/"))
	assert.NotEqual(t, GitHubScopeAsWritten("https://github.com/acme"), GitHubScopeAsWritten("https://www.github.com/acme"))
	assert.Equal(t, GitHubScope("https://ghes.corp.example/acme"), GitHubScopeAsWritten("https://ghes.corp.example/acme"),
		"a host with no alias has one key")
	for _, u := range []string{"", "https://www.github.com", "not a url"} {
		assert.Empty(t, GitHubScopeAsWritten(u), "%q must not yield a scope key", u)
	}
}
