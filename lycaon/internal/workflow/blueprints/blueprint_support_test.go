package blueprints

import (
	"testing"

	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
)

func TestSupportsBlueprints(t *testing.T) {
	if workflowdef.SupportsBlueprints(workflowdef.Manifest{}) {
		t.Fatal("empty manifest must not support blueprints")
	}
	if !workflowdef.SupportsBlueprints(workflowdef.Manifest{Blueprint: &workflowdef.BlueprintDef{}}) {
		t.Fatal("blueprint block without path must support blueprints")
	}
}

func TestManifestSummarySupportsBlueprints(t *testing.T) {
	with := workflowdef.Manifest{ID: "plan", Version: "1.0.0", Name: "Plan", Blueprint: &workflowdef.BlueprintDef{}}
	sum := with.Summary()
	if !sum.SupportsBlueprints {
		t.Fatal("summary must set supports_blueprints when manifest declares blueprint")
	}
	without := workflowdef.Manifest{ID: "recon-pack", Version: "1.0.0", Name: "Recon"}
	if without.Summary().SupportsBlueprints {
		t.Fatal("summary must omit supports_blueprints when manifest has no blueprint block")
	}
}

func TestCompatibleWorkflowIDsConvention(t *testing.T) {
	featured := true
	manifests := []workflowdef.Manifest{
		{ID: "plan", Featured: &featured, Blueprint: &workflowdef.BlueprintDef{}},
		{ID: "options", Blueprint: &workflowdef.BlueprintDef{Path: blueprint.ConventionPath("options-selection.md")}},
		{ID: "implement"},
	}
	// A featured manifest leads, whatever its id.
	ids := CompatibleWorkflows(blueprint.ConventionPath("foo.md"), manifests).IDs
	if len(ids) != 2 || ids[0] != "plan" {
		t.Fatalf("ids = %#v", ids)
	}
	if CompatibleWorkflows("@plan", manifests).IDs != nil {
		t.Fatal("@plan must yield no compatible workflows")
	}
}

func TestBlueprintLabelsFollowCompatibleWorkflowDeclarations(t *testing.T) {
	catalog, _, err := workflowdef.LoadPackManifestsForCatalog(nil)
	testutil.FailErr(t, "workflowdef.LoadPackManifestsForCatalog failed", err)
	path := blueprint.ConventionPath("source.md")
	for key, manifest := range catalog {
		resolved, err := workflowdef.ResolveManifestChain(manifest, catalog)
		testutil.FailErr(t, "workflowdef.ResolveManifestChain failed", err)
		for _, declares := range []bool{false, true} {
			for _, additional := range []bool{false, true} {
				m := resolved
				if !declares {
					m.BlueprintLabel = ""
				}
				manifests := []workflowdef.Manifest{m}
				if additional {
					manifests = append(manifests, workflowdef.Manifest{ID: "another-workflow", Blueprint: &workflowdef.BlueprintDef{}})
				}
				compat := CompatibleWorkflows(path, manifests)
				want := "Blueprint"
				if len(compat.IDs) == 1 && compat.IDs[0] == m.ID && m.BlueprintLabel != "" {
					want = m.BlueprintLabel
				}
				if compat.Label != want {
					t.Errorf("%s compatible %v: label %q, want %q", key, compat.IDs, compat.Label, want)
				}
			}
		}
	}
}
