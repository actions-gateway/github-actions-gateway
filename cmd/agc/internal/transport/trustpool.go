// Package transport contains shared HTTP transport configuration helpers
// for the AGC, including the trust pool that validates the per-tenant egress
// proxy's self-signed TLS certificate — and, on GHES, the private CA fronting the
// appliance — without losing the ability to validate upstream GitHub endpoints
// over the proxy's CONNECT tunnel.
package transport

import (
	"crypto/x509"
	"fmt"
)

// BuildTrustPool returns an x509 cert pool seeded from the system root store and
// extended with every supplied PEM, for use as the TLSClientConfig.RootCAs of the
// AGC's shared http.Transport. The sources are the per-tenant egress proxy's
// self-signed CA and, when the gateway sets spec.githubCABundleRef, the CA fronting
// its GHES appliance.
//
//   - every PEM empty (or none supplied): returns (nil, nil), which callers treat
//     as "use the default transport unchanged".
//   - a non-empty PEM containing no parseable certificate: returns an error.
//   - the system cert pool cannot be loaded: returns an error.
//
// Extending never replaces: only the supplied proxy CA can validate the proxy's
// *.svc.cluster.local hostname (no public CA issues for that suffix), while the
// system roots still validate api.github.com and the Actions endpoints over the
// CONNECT tunnel. See docs/design/05-security.md § 5.2 ("Cross-Tenant Proxy CA
// Trust").
func BuildTrustPool(pems ...[]byte) (*x509.CertPool, error) {
	var pool *x509.CertPool
	for _, certPEM := range pems {
		if len(certPEM) == 0 {
			continue
		}
		if pool == nil {
			var err error
			if pool, err = x509.SystemCertPool(); err != nil {
				return nil, fmt.Errorf("load system CA pool: %w", err)
			}
		}
		if !pool.AppendCertsFromPEM(certPEM) {
			return nil, fmt.Errorf("CA PEM contained no valid certificates")
		}
	}
	return pool, nil
}
