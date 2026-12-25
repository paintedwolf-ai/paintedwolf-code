package sourcerelations

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
)

// A version path opens the root whose rows spelled it, even when one root is
// labeled with another's id.
func TestVersionPathNamesTheRootThatSpelledIt(t *testing.T) {
	roots := []projectroot.RootRef{{ID: "r1", Label: "app"}, {ID: "r2"}, {ID: "r3", Label: "r1"}, {ID: "r4", Label: "docs", Outside: true}}
	for range 2 {
		for _, root := range roots {
			label := (&rootBinder{cfg: RootConfig{Root: root}}).label()
			got, ok := findVisibleRootByLabel(roots, label)
			if ok == root.Outside || ok && got.ID != root.ID {
				t.Errorf("%q spelled by %s opened %q (found %v)", label, root.ID, got.ID, ok)
			}
		}
		slices.Reverse(roots)
	}
}
