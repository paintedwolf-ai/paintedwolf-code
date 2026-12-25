package webresearch

import (
	"strings"
	"testing"
)

func TestPackageRegistryParsersRefuseMissingCatalogEndpoint(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		body  string
		parse func([]byte, Settings, string) ([]WebHit, error)
	}{
		{name: "jsr", body: `{"items":[]}`, parse: parseJsrHits},
		{name: "rubygems", body: `[{"name":"rack"}]`, parse: parseRubygemsHits},
		{name: "pkg_go_dev", body: `{"items":[]}`, parse: parsePkgGoDevHits},
		{name: "pub_dev", body: `{"packages":[]}`, parse: parsePubDevHits},
		{name: "hex", body: `[]`, parse: parseHexHits},
		{name: "hackage", body: `[]`, parse: parseHackageHits},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			hits, err := tc.parse([]byte(tc.body), Settings{}, "missing-provider")
			if err == nil || !strings.Contains(err.Error(), "missing catalog endpoint") {
				t.Fatalf("parse(%s) = (%v, %v), want missing catalog endpoint error", tc.name, hits, err)
			}
		})
	}
}
