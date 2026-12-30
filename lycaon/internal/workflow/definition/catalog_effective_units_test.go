package definition_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
)

// catalogWorkflowIDs lists the startable workflows; sealed retired versions stay
// resolvable for pinned runs and are not part of the start catalog.
func catalogWorkflowIDs(t *testing.T, catalog *extpacks.EffectiveCatalog) map[string]bool {
	t.Helper()
	manifests, _, err := workflowdef.LoadPackManifestsForCatalog(catalog)
	testutil.FailErr(t, "loadCatalogManifestsWithSources failed", err)
	ids := map[string]bool{}
	for _, m := range manifests {
		if !m.Retired {
			ids[m.ID] = true
		}
	}
	return ids
}

func TestCatalogWorkflowsHonorDisabledPack(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	stock, err := extpackstest.Resolve(t.Context(), extpacks.EmptyDesired(), nil)
	testutil.FailErr(t, "resolve enabled catalog", err)

	if !catalogWorkflowIDs(t, stock)["bugbash"] {
		t.Fatal("precondition: bugbash must be in the effective catalog")
	}

	eff, err := extpackstest.Resolve(t.Context(), extpackstest.Disabled("painted-wolf/bugbash"), nil)
	testutil.FailErr(t, "extpacks.effective catalog resolve failed", err)
	if catalogWorkflowIDs(t, eff)["bugbash"] {
		t.Fatal("bugbash workflow must not load when painted-wolf/bugbash is disabled")
	}

	if !catalogWorkflowIDs(t, stock)["bugbash"] {
		t.Fatal("bugbash workflow must return once the pack is enabled again")
	}
}

func TestCatalogWorkflowsHonorDisabledUnit(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	desired := extpacks.DesiredState{
		Format:   extpacks.DesiredFormat,
		Disabled: []string{"workflows/options"},
	}
	eff, err := extpackstest.Resolve(t.Context(), desired, nil)
	testutil.FailErr(t, "extpacks.effective catalog resolve failed", err)

	ids := catalogWorkflowIDs(t, eff)
	if ids["options"] {
		t.Fatal("options workflow must not load when workflows/options is disabled")
	}
	if !ids["plan"] {
		t.Fatal("disabling one unit must not drop unrelated workflows")
	}
}

func TestSealedWorkflowArchivesMatchExactExpectedSet(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	stock := extpackstest.StockCatalog(t)
	manifests, sources, err := workflowdef.LoadPackManifestsForCatalog(stock)
	testutil.FailErr(t, "LoadPackManifestsForCatalog", err)

	var archived []string
	for key, src := range sources {
		if src.Origin == workflowdef.OriginArchive {
			if !manifests[key].Retired {
				t.Fatalf("archived manifest %s must be marked Retired", key)
			}
			archived = append(archived, key)
		}
	}
	if len(archived) == 0 {
		t.Fatal("expected sealed archived workflow manifests in stock catalog")
	}
	// Verify every archived unit in the stock catalog is accounted for 1-to-1.
	want := map[string]bool{}
	for _, unitID := range stock.LoadedUnitIDs() {
		archiveKey, rest, ok := extpacks.SplitArchiveUnitID(unitID)
		if !ok || rest != "workflow" {
			continue
		}
		data, _, ok := stock.UnitContent(unitID)
		if !ok {
			continue
		}
		m, err := workflowdef.ParseManifestYAML(data)
		testutil.FailErr(t, "ParseManifestYAML "+archiveKey, err)
		want[workflowdef.ManifestKey(m.ID, m.Version)] = true
	}
	if len(archived) != len(want) {
		t.Fatalf("archived manifests = %v (count %d), want exact set of %d archived catalog units", archived, len(archived), len(want))
	}
	for _, key := range archived {
		if !want[key] {
			t.Fatalf("unexpected archived manifest %s not in catalog archive units", key)
		}
	}
}
