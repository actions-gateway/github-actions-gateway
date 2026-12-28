package scalesetrecord

import (
	"net/url"
	"slices"
	"strings"
)

// PublicGitHubHost is the host GitHubScope keys public GitHub on, and
// PublicGitHubAliases the other spellings githubapp.DeriveAPIBaseURL sends to the same
// API. A test in cmd/gmc/internal/scalesetscope holds the two lists together.
const PublicGitHubHost = "github.com"

var PublicGitHubAliases = []string{"www.github.com", "api.github.com"}

// GitHubScope returns the scale-set namespace a gateway's githubURL reaches, as a
// comparable key: lowercased host and path, no trailing slash. GitHub owner and repo
// names are case-insensitive, so ".../Acme" and ".../acme" are one scope. The port is
// dropped (Hostname), which merges two GHES endpoints sharing a host. A trailing dot
// is dropped, since "github.com." resolves as "github.com" does. The www.github.com
// and api.github.com spellings fold to github.com, because the AGC addresses all
// three as public GitHub. Each errs toward rejecting, the safe direction for a guard
// against sharing. Returns "" when the URL does not parse or names no host
// or path; validation.GitHubURL rejects those at the gateway's own admission, so a
// stored gateway always yields a key.
func GitHubScope(raw string) string {
	host, path := scopeParts(raw)
	if host == "" {
		return ""
	}
	host = strings.TrimSuffix(host, ".")
	if slices.Contains(PublicGitHubAliases, host) {
		host = PublicGitHubHost
	}
	return host + "/" + path
}

// PublicGitHubAlias reports whether host is one of the alias spellings GitHubScope
// folds to github.com, compared without regard to case.
func PublicGitHubAlias(host string) bool {
	return slices.Contains(PublicGitHubAliases, strings.ToLower(host))
}

// GitHubScopeAsWritten is GitHubScope without the alias fold or the trailing-dot
// drop, so www.github.com and github.com stay two keys.
func GitHubScopeAsWritten(raw string) string {
	host, path := scopeParts(raw)
	if host == "" {
		return ""
	}
	return host + "/" + path
}

// scopeParts returns the lowercased host and slash-trimmed path of a githubURL, or two
// empty strings when either is missing.
func scopeParts(raw string) (host, path string) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", ""
	}
	host = strings.ToLower(u.Hostname())
	path = strings.ToLower(strings.Trim(u.Path, "/"))
	if host == "" || path == "" {
		return "", ""
	}
	return host, path
}
