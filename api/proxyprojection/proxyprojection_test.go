package proxyprojection_test

import (
	"errors"
	"reflect"
	"testing"

	"github.com/actions-gateway/github-actions-gateway/api/apinames"
	"github.com/actions-gateway/github-actions-gateway/api/proxyprojection"
)

func TestFind(t *testing.T) {
	const legacy, current = "proxy-share-a-b-c", "proxy-share.a.b-c"
	mine := map[string]string{proxyprojection.NamespaceKey: "a", proxyprojection.NameKey: "b-c"}
	twin := map[string]string{proxyprojection.NamespaceKey: "a", proxyprojection.NameKey: "b-c", proxyprojection.LegacyNameKey: legacy}
	other := map[string]string{proxyprojection.NamespaceKey: "a-b", proxyprojection.NameKey: "c"}

	for _, tc := range []struct {
		name string
		live map[string]map[string]string
		want string
	}{
		{"nothing projected", nil, ""},
		{"a v2.2 GMC wrote the legacy name alone", map[string]map[string]string{legacy: mine}, legacy},
		{"both written, so the one a v2.2 GMC also refreshes", map[string]map[string]string{legacy: mine, current: twin}, legacy},
		{"only the current name is written", map[string]map[string]string{current: mine}, current},
		{"another pool holds the legacy name", map[string]map[string]string{legacy: other, current: mine}, current},
		{"another pool holds the legacy name and nothing else is written", map[string]map[string]string{legacy: other}, ""},
		{"a v2.2 GMC withdrew the legacy twin", map[string]map[string]string{current: twin}, ""},
		{"a v2.2 GMC gave the withdrawn legacy name to another pool", map[string]map[string]string{legacy: other, current: twin}, ""},
		{"the current name holds another pool's data", map[string]map[string]string{current: other}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := proxyprojection.Find(func(name string) (map[string]string, bool, error) {
				data, ok := tc.live[name]
				return data, ok, nil
			}, apinames.ProxyShare, "a", "b-c")
			if err != nil {
				t.Fatal(err)
			}
			var want *proxyprojection.Found
			if tc.want != "" {
				want = &proxyprojection.Found{Name: tc.want, Data: tc.live[tc.want]}
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("Find = %+v, want %+v", got, want)
			}
		})
	}

	for _, failing := range []string{legacy, current} {
		t.Run("a failed read of "+failing+" is an error, not an absence", func(t *testing.T) {
			boom := errors.New("boom")
			_, err := proxyprojection.Find(func(name string) (map[string]string, bool, error) {
				if name == failing {
					return nil, false, boom
				}
				return nil, false, nil
			}, apinames.ProxyShare, "a", "b-c")
			if !errors.Is(err, boom) {
				t.Errorf("Find returned error %v, want %v", err, boom)
			}
		})
	}
}
