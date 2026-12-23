package invariants_test

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/extpacks"
	workflowcatalog "github.com/lycaon/lycaon/internal/workflow/catalog"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
)

func bundledManifests(t *testing.T) map[string]workflowdef.Manifest {
	reg, err := workflowdef.RegistryFromDirs("")
	if err != nil {
		t.Fatalf("load workflow registry: %v", err)
	}
	all := reg.All()
	if len(all) == 0 {
		t.Fatal("empty workflow registry")
	}
	return all
}

func productCatalog(t *testing.T) []api.WorkflowSummary {
	rows, err := workflowcatalog.Resolver{}.ListResolved(context.Background(), "", "")
	if err != nil {
		t.Fatalf("resolve workflow catalog: %v", err)
	}
	return rows
}

func TestStockScannerDiscovery(t *testing.T) {
	packs, err := extpacks.DiscoverStock()
	if err != nil {
		t.Fatalf("discover stock packs: %v", err)
	}
	guidance := false
	for _, p := range packs {
		switch p.ID {
		case "painted-wolf/scanners":
			t.Errorf("painted-wolf/scanners is discovered; it was renamed painted-wolf/scan-guidance")
		case "painted-wolf/scan-guidance":
			guidance = true
		}
	}
	if !guidance {
		t.Errorf("painted-wolf/scan-guidance is not discovered")
	}
}

func TestLaunchWorkflowCatalog(t *testing.T) {
	if m, ok := bundledManifests(t)["bugbash@1.1.1"]; !ok {
		t.Errorf("bugbash@1.1.1 is not bundled")
	} else if s := m.Summary(); m.Topology != "bugbash" || !m.IsCatalogVisible() || s.Topology != "bugbash" || s.Trigger != "/bugbash" {
		t.Errorf("bugbash@1.1.1: topology %q, visible %t, summary %+v; want topology bugbash, visible, trigger /bugbash", m.Topology, m.IsCatalogVisible(), s)
	}
	want := map[string]string{"bugbash": "/bugbash", "options": "/options", "plan": ""}
	for _, row := range productCatalog(t) {
		if row.ID == "implement" {
			t.Errorf("implement attaches only at session creation and must not be in the product catalog")
		}
		if trigger, ok := want[row.ID]; ok {
			if trigger != "" && row.Trigger != trigger {
				t.Errorf("%s has trigger %q, want %q", row.ID, row.Trigger, trigger)
			}
			delete(want, row.ID)
		}
	}
	for id := range want {
		t.Errorf("the product catalog has no %s", id)
	}
}

func TestAmbientRegistry(t *testing.T) {
	catalog := bundledManifests(t)
	ref, err := workflowdef.LoadRegistryConfig(extpacks.Bundled(config.PlatformFlows))
	if err != nil {
		t.Fatalf("load bundled workflow registry: %v", err)
	}
	if err := workflowdef.ValidateAmbientAttachBijection(catalog, ref); err != nil {
		t.Errorf("%v", err)
	}
}
