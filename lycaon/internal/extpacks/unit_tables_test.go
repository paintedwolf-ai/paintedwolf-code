package extpacks

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Each attached project resolves its own catalog; projects that resolve to
// the same units must not each retain a copy of every unit.
func TestProjectCatalogsShareEqualUnitTables(t *testing.T) {
	content, err := DiscoverAllContent(nil)
	testutil.FailErr(t, "discover content", err)
	tables := map[uintptr]int{}
	var catalogs []*EffectiveCatalog
	for _, project := range []string{"/projects/a", "/projects/b", "/projects/c", "/projects/d"} {
		eff := Resolve(t.Context(), ResolveInput{Packs: content, Desired: EmptyDesired(), ProjectID: project})
		catalogs = append(catalogs, eff)
		tables[reflect.ValueOf(eff.Units).Pointer()]++
		tables[reflect.ValueOf(eff.Loaded).Pointer()]++
	}
	if len(tables) != 2 {
		t.Fatalf("%d project catalogs with equal units retain %d unit maps, want 2", len(catalogs), len(tables))
	}

	disabled := Resolve(t.Context(), ResolveInput{Packs: content, Desired: desiredWithDisabledPack("painted-wolf/plan"), ProjectID: "/projects/e"})
	if reflect.ValueOf(disabled.Units).Pointer() == reflect.ValueOf(catalogs[0].Units).Pointer() {
		t.Fatal("a catalog with different units shares another catalog's unit map")
	}
	if disabled.HasLoaded("workflows/plan") || !catalogs[0].HasLoaded("workflows/plan") {
		t.Fatal("shared unit maps changed which units each catalog loads")
	}
}
