package apinames_test

import (
	"strings"
	"testing"

	"github.com/actions-gateway/github-actions-gateway/api/apinames"
	"k8s.io/apimachinery/pkg/util/validation"
)

func TestProjectionSeparatesPoolsWhoseLegacyNamesCollide(t *testing.T) {
	longNS, longName := strings.Repeat("n", 63), strings.Repeat("p", 52)
	pools := [][2]string{
		{"a-b", "c"}, {"a", "b-c"}, {"a", "b"}, {"a-b-c", "d"}, {"a", "b-c-d"}, {"a-b", "c-d"},
		{longNS, longName}, {longNS[:62] + "m", longName}, {longNS, longName[:51] + "q"},
	}
	seen := map[string]string{}
	for _, kind := range []string{apinames.ProxyShare, apinames.ProxyAttribution} {
		if a, b := apinames.LegacyProjection(kind, "a-b", "c"), apinames.LegacyProjection(kind, "a", "b-c"); a != b {
			t.Fatalf("the premise is gone: legacy names %q and %q differ", a, b)
		}
		for _, p := range pools {
			got := apinames.Projection(kind, p[0], p[1])
			id := kind + " " + p[0] + "/" + p[1]
			if other, dup := seen[got]; dup {
				t.Errorf("%s and %s both derive %q", other, id, got)
			}
			seen[got] = id
			if errs := validation.IsDNS1123Subdomain(got); len(errs) > 0 {
				t.Errorf("Projection for %s = %q is not an object name: %v", id, got, errs)
			}
			if legacy := apinames.LegacyProjection(kind, p[0], p[1]); seen[legacy] != "" {
				t.Errorf("%s's legacy name %q is a current name", id, legacy)
			}
		}
	}
}
