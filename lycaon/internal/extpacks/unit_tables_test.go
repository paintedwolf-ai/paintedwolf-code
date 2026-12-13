package extpacks

import (
	"reflect"
	"runtime"
	"testing"
	"weak"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Each attached project resolves its own catalog; projects that resolve to
// the same units must not each retain a copy of every unit.
func TestProjectCatalogsShareEqualUnitTables(t *testing.T) {
	content, err := DiscoverAllContent(t.Context(), nil)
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

// A table no catalog holds is dropped, so the shared set stays bounded by
// the catalogs alive.
func TestCollectedUnitTablesAreDropped(t *testing.T) {
	units := map[string]UnitEffective{"guidance/collected": {ID: "guidance/collected", Status: UnitStatusLoaded}}
	key := unitTablesDigest(units)
	collected := weak.Make(&unitTables{})
	runtime.GC()
	if collected.Value() != nil {
		t.Fatal("fixture table survived collection")
	}
	unitTablesMu.Lock()
	sharedUnitTables[key] = collected
	sharedUnitTables[unitTablesKey{1}] = collected
	unitTablesMu.Unlock()

	adopted := internUnitTables(units, units)
	unitTablesMu.Lock()
	_, stale := sharedUnitTables[unitTablesKey{1}]
	live := sharedUnitTables[key].Value()
	unitTablesMu.Unlock()
	if stale || live != adopted || reflect.ValueOf(adopted.units).Pointer() != reflect.ValueOf(units).Pointer() {
		t.Fatalf("collected tables were not replaced (stale entry kept=%t, adopted live=%t)", stale, live == adopted)
	}
}
