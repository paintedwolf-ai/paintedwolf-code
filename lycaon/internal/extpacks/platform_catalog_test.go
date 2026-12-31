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
	platformID := extpacks.UnitIDFor(extpacks.PlatformPackID, catalog)
	id := extpacks.UnitIDFor("acme/a", catalog)
	control := extpacks.UnitIDFor("acme/a", "tools/control.yaml")
	if !hasDiagnostic(eff.Diagnostics, extpacks.DiagPlatformCatalogRefused, id) {
		t.Fatalf("pack relation catalog was not refused: %v", eff.Diagnostics)
	}
	if hasDiagnostic(eff.Diagnostics, extpacks.DiagPlatformCatalogRefused, platformID) {
		t.Fatalf("platform relation catalog was refused: %v", eff.Diagnostics)
	}
	if hasDiagnostic(eff.Diagnostics, extpacks.DiagPlatformCatalogRefused, control) {
		t.Fatal("an ordinary tools file was refused")
	}
	if _, ok := eff.Units[id]; ok {
		t.Fatalf("refused catalog resolved as a unit: %+v", eff.Units[id])
	}
	winner, ok := eff.Units[platformID]
	if !ok || winner.WinnerPackID != extpacks.PlatformPackID {
		t.Fatalf("platform relation catalog winner was not retained: ok=%v winner=%+v", ok, winner)
	}
	if _, ok := eff.Units[control]; !ok {
		t.Fatal("control unit did not resolve")
	}
}
