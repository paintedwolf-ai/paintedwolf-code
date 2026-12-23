// Package denvocabtest decodes bundled enums independently of the generators.
package denvocabtest

import (
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/testutil"
)

// StringEnums returns the bundle's complete named string enum surface.
func StringEnums(t *testing.T, raw []byte) map[string][]string {
	t.Helper()
	var bundle struct {
		Components struct {
			Schemas map[string]struct {
				Type string   `yaml:"type"`
				Enum []string `yaml:"enum"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	testutil.FailErr(t, "decode OpenAPI schemas", yaml.Unmarshal(raw, &bundle))
	enums := make(map[string][]string)
	for name, schema := range bundle.Components.Schemas {
		if schema.Type == "string" && len(schema.Enum) > 0 {
			enums[name] = schema.Enum
		}
	}
	return enums
}
