// Package releasecontracttest reads the published retirement catalog for tests.
package releasecontracttest

import (
	"encoding/json"
	"maps"
	"slices"
)

// RetiredToolNames returns the sorted tool names that the retirement catalog
// (schemas/agent-public-retirements.json) records.
func RetiredToolNames(catalog []byte) ([]string, error) {
	var decoded struct {
		Vocabularies struct {
			Tools map[string]json.RawMessage `json:"tools"`
		} `json:"vocabularies"`
	}
	if err := json.Unmarshal(catalog, &decoded); err != nil {
		return nil, err
	}
	return slices.Sorted(maps.Keys(decoded.Vocabularies.Tools)), nil
}
