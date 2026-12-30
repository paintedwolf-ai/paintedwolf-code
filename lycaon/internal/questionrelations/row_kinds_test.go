package questionrelations

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
)

// The catalog names every kind that the rows of a question relation can have,
// so a person is asked about what the relation then shows.
func TestRowKindsAreTheOnesTheCatalogDeclares(t *testing.T) {
	for name, kinds := range map[recordrelations.Name][]rowKind{
		recordrelations.Tasks: taskKinds, recordrelations.Requirements: requirementKinds, recordrelations.Events: eventKinds,
	} {
		rel, ok := recordrelations.Lookup(string(name))
		if !ok {
			t.Fatalf("%s is not in the catalog", name)
		}
		var used []recordrelations.Kind
		for _, kind := range kinds {
			used = append(used, kind.permission)
		}
		slices.Sort(used)
		declared := rel.Kinds()
		slices.Sort(declared)
		if used = slices.Compact(used); !slices.Equal(used, declared) {
			t.Errorf("%s has rows of kinds %v and declares %v", name, used, declared)
		}
	}
}
