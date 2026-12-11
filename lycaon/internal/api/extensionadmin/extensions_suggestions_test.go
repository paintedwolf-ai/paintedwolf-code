package extensionadmin

import (
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
)

// A loaded unit counts toward a summarized kind exactly when its kind root is
// that kind, whatever else its name contains.
func TestSuggestionContributesCountsExactKindRoots(t *testing.T) {
	for _, kind := range contributesKinds {
		for _, unitKind := range []string{kind.root, kind.root + "-extra", "host/" + kind.root, "contributions/other"} {
			for n := range 3 {
				eff := &extpacks.EffectiveCatalog{Units: map[string]extpacks.UnitEffective{}}
				for i := range n {
					id := unitKind + "/u" + strconv.Itoa(i)
					eff.Units[id] = extpacks.UnitEffective{ID: id, Kind: unitKind, Status: extpacks.UnitStatusLoaded, WinnerPackID: "p"}
				}
				eff.Units[kind.root+"/other"] = extpacks.UnitEffective{ID: kind.root + "/other", Kind: kind.root, Status: extpacks.UnitStatusLoaded, WinnerPackID: "q"}
				got := suggestionContributes(eff, "p", "1.0.0")
				parts := strings.TrimSuffix(got, "1.0.0")
				counted := unitKind == kind.root && n > 0
				if counted == (parts == "") {
					t.Errorf("%d units of %s under %s: %q", n, unitKind, kind.root, got)
				}
				if counted && (n > 1 || kind.counted) != strings.HasPrefix(parts, strconv.Itoa(n)+" ") {
					t.Errorf("%d units of %s: count shown %q", n, kind.root, got)
				}
			}
		}
	}
}
