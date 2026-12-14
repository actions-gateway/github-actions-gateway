package controller

import (
	"slices"

	"github.com/actions-gateway/github-actions-gateway/api/apiconditions"
	gmcv2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/actions-gateway/github-actions-gateway/gmc/internal/allowlist"
)

// GitHubHostNotAllowlisted reports whether ep's egress leaves out host, the GitHub
// host of a referrer bound to it: the verdict that sets ep's GitHubEgressIncomplete
// condition with reason GitHubHostNotAllowlisted. A nil al covers nothing, as in
// the reconciler.
func GitHubHostNotAllowlisted(ep *gmcv2.EgressProxy, host string, al *allowlist.EgressDestinationAllowlist) bool {
	if host == "" || slices.Contains(githubEgressFQDNs, gitHubHostName(host)) || emittableGitHubHost(host, al) {
		return false
	}
	gap := evalGitHubEgressIncomplete(ep, referrerGitHubHosts{refused: []string{host}})
	return gap.reason == apiconditions.ReasonGitHubHostNotAllowlisted
}

// IsGitHubHostname reports whether host is a DNS name, the only kind an allowlist
// entry can admit.
func IsGitHubHostname(host string) bool {
	return isGitHubHostname(host)
}
