package extpacks_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
)

// Only the platform declares record relations: a pack that ships the
// relation catalog is refused and contributes nothing, while the platform
// catalog winner is retained.
func TestRecordRelationCatalogIsPlatformOnly(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const catalog = "tools/record-relations.yaml"
	writePackWithUnits(t, dir, "pack-platform", extpacks.PlatformPackID, map[string]string{
		catalog: "relations:\n  base:\n    database: records\n",
	})
	writePackWithUnits(t, dir, "pack-a", "acme/a", map[string]string{
		catalog:              "relations:\n  extra:\n    database: records\n",
		"tools/control.yaml": "tools: {}\n",
	})
	eff := extpacks.Resolve(t.Context(), extpacks.ResolveInput{
		Packs: []extpacks.PackContent{
			inventoryUnitPack(t, dir, "pack-platform", extpacks.PlatformPackID),
			inventoryUnitPack(t, dir, "pack-a", "acme/a"),
		},
		Desired: enabledExtensionPacks("acme/a"),
	})
	// Both packs name the same unit, so the refusal is told apart by its pack.
	id := extpacks.UnitIDFor("acme/a", catalog)
	control := extpacks.UnitIDFor("acme/a", "tools/control.yaml")
	refused := 0
	for _, d := range eff.Diagnostics {
		if d.Code != extpacks.DiagPlatformCatalogRefused {
			continue
		}
		refused++
		if d.UnitID != id || d.PackID != "acme/a" {
			t.Fatalf("refused %s of %s, want only %s of acme/a", d.UnitID, d.PackID, id)
		}
	}
	if refused != 1 {
		t.Fatalf("catalog refusals = %d, want 1: %v", refused, eff.Diagnostics)
	}
	winner, ok := eff.Units[id]
	if !ok || winner.WinnerPackID != extpacks.PlatformPackID {
		t.Fatalf("platform relation catalog winner was not retained: ok=%v winner=%+v", ok, winner)
	}
	if len(winner.Contributions) != 1 {
		t.Fatalf("refused catalog still contributes: %+v", winner.Contributions)
	}
	if _, ok := eff.Units[control]; !ok {
		t.Fatal("control unit did not resolve")
	}
}
