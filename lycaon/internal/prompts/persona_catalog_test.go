package prompts

import (
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestHintCodeRowsFollowTheirCatalog(t *testing.T) {
	catalog := func(instead string) *extpacks.EffectiveCatalog {
		body := []byte("spec_version: '1.0'\nid: SAME_CODE\ninstead: " + instead + "\n")
		unit := extpacks.UnitEffective{
			ID: "policy/SAME_CODE", Kind: "policy", WinnerPackID: "test/rules",
			Content: body, Status: extpacks.UnitStatusLoaded,
			Contributions: []extpacks.UnitContribution{{PackID: "test/rules", Path: extpacks.OnDisk("SAME_CODE.yaml"), Content: body}},
		}
		units := map[string]extpacks.UnitEffective{unit.ID: unit}
		return &extpacks.EffectiveCatalog{Revision: "rows-" + instead, Units: units, Loaded: units}
	}
	for _, instead := range []string{"first", "second", "first"} {
		rows, err := loadHintCodeRowsCached(catalog(instead))
		testutil.FailErr(t, "load rows", err)
		if got := rows["SAME_CODE"].Instead; got != instead {
			t.Fatalf("instead = %q, want the catalog's %q", got, instead)
		}
	}
}

func TestLoadAgentToolSurfaceRequiresCatalogBoundProfiles(t *testing.T) {
	if _, err := LoadAgentToolSurface("implement", nil, nil, nil, nil, nil); err == nil {
		t.Fatal("surface fell back to process-global profiles")
	}
}

func TestToolSchemaCacheRequiresCatalogRevision(t *testing.T) {
	if _, err := loadToolSchemaCached(&extpacks.EffectiveCatalog{}); err == nil {
		t.Fatal("schema cache accepted a catalog without an identity")
	}
}
