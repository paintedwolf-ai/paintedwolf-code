package invariants

import "github.com/lycaon/lycaon/test/contract/internal/wirespec"

// OpenAPI returns the published wire contract shared by all rule families.
func OpenAPI(c *Corpus) *wirespec.Spec {
	return Part(c, "openapi", func() (*wirespec.Spec, error) {
		return wirespec.ParseSpec(c.Bytes("docs/openapi.yaml"))
	})
}
