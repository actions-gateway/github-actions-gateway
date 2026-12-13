package v2

import (
	"context"
	"fmt"

	agcv2 "github.com/actions-gateway/github-actions-gateway/api/v2"
	"github.com/actions-gateway/github-actions-gateway/gmc/internal/allowlist"
	"github.com/actions-gateway/github-actions-gateway/gmc/internal/controller"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// proxyBinding is one way a referrer binds its GitHub host to an EgressProxy: the
// ref, and the field that names it, for the warning.
type proxyBinding struct {
	ref   *agcv2.ProxyObjectRef
	field string
}

// gitHubHostWarnings returns a warning for each EgressProxy the bindings name whose
// egress leaves out host, by the verdict that sets the proxy's GitHubEgressIncomplete
// condition (controller.GitHubHostNotAllowlisted). It never refuses a write: the
// reconciler is the enforcement point, so a failed read only drops that proxy's
// warning. A cross-namespace proxy that does not grant referrerNS is skipped, as the
// reconciler skips it.
func gitHubHostWarnings(ctx context.Context, reader client.Reader, al *allowlist.EgressDestinationAllowlist,
	referrerNS, host string, bindings []proxyBinding) admission.Warnings {
	if reader == nil || host == "" {
		return nil
	}
	var out admission.Warnings
	seen := map[client.ObjectKey]bool{}
	for _, b := range bindings {
		key, ok := proxyRefKey(b.ref, referrerNS)
		if !ok || seen[key] {
			continue
		}
		seen[key] = true
		var ep agcv2.EgressProxy
		if err := reader.Get(ctx, key, &ep); err != nil {
			logf.FromContext(ctx).V(1).Info("GitHub host allowlist warning skipped: EgressProxy unreadable",
				"egressProxy", key.String(), "reason", err.Error())
			continue
		}
		if key.Namespace != referrerNS && !controller.ProxyShareGranted(&ep, referrerNS) {
			continue
		}
		if controller.GitHubHostNotAllowlisted(&ep, host, al) {
			out = append(out, gitHubHostWarning(b.field, key, referrerNS, host))
		}
	}
	return out
}

// gitHubHostWarning names the field, the proxy, the host, and the one change that
// admits the host.
func gitHubHostWarning(field string, proxy client.ObjectKey, referrerNS, host string) string {
	name := proxy.Name
	if proxy.Namespace != referrerNS {
		name = proxy.String()
	}
	if !controller.IsGitHubHostname(host) {
		return fmt.Sprintf("%s: GitHub host %q is not a DNS hostname, so no platform egress allowlist entry can admit it, "+
			"and EgressProxy %q does not allow egress to it; runners behind that proxy cannot reach GitHub. "+
			"Name the GitHub Enterprise Server appliance by hostname in the ActionsGateway's spec.githubURL",
			field, host, name)
	}
	return fmt.Sprintf("%s: the platform egress allowlist does not cover GitHub host %q, "+
		"so EgressProxy %q does not allow egress to it; runners behind that proxy cannot reach GitHub "+
		"until a platform admin adds the host to the GMC --allowed-egress-fqdns flag",
		field, host, name)
}
