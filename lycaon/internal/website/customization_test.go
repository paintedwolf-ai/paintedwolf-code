package website

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"gopkg.in/yaml.v3"
)

func sampleOverlay() *CustomizationOverlay {
	return &CustomizationOverlay{
		Layers:    []CustomizationLayer{{ID: "project", Label: "Project", Path: "{repo}/overlay", Purpose: "overrides"}},
		Surfaces:  []CustomizationSurface{{ID: "workflows", Label: "Workflows", Dir: "workflows", OverrideAt: "{project}/workflows/<id>.yaml"}},
		Workflows: map[string]OverlayWorkflow{"b": {Description: "from overlay"}},
	}
}

func TestMergeCustomizationOrdersTiersAndFallsBackToOverlayCopy(t *testing.T) {
	workflows := []rawWorkflowYAML{
		{ID: "a", Attach: &attachYAML{Policy: string(workflowdef.AttachPolicySessionCreate)}, SurfaceProfile: "s"},
		{ID: "c", Trigger: "/c", Description: "from yaml"},
		{ID: "b", Trigger: "/b"},
	}
	out, err := MergeCustomization(sampleOverlay(), workflows)
	if err != nil {
		t.Fatalf("MergeCustomization: %v", err)
	}
	want := []CustomizationWorkflow{
		{ID: "b", Trigger: "/b", Tier: "catalog", Description: "from overlay", UserFacing: true},
		{ID: "c", Trigger: "/c", Tier: "catalog", Description: "from yaml", UserFacing: true},
		{ID: "a", Tier: "system", Surface: "s"},
	}
	if len(out.Workflows) != len(want) {
		t.Fatalf("workflows = %+v", out.Workflows)
	}
	for i := range want {
		if out.Workflows[i] != want[i] {
			t.Errorf("workflow[%d] = %+v, want %+v", i, out.Workflows[i], want[i])
		}
	}
	overlay := sampleOverlay()
	overlay.Workflows["absent"] = OverlayWorkflow{Description: "stale"}
	if _, err := MergeCustomization(overlay, workflows); err == nil {
		t.Fatal("stale overlay workflow accepted")
	}
	if _, err := MergeCustomization(nil, workflows); err == nil {
		t.Fatal("nil overlay accepted")
	}
}

// The docs catalog lists the workflows the engine loads from the stock packs,
// in the tier their attach policy gives them.
func TestRenderCustomizationYAMLProjectsTheStockWorkflows(t *testing.T) {
	overlay := sampleOverlay()
	overlay.Workflows = nil
	raw, err := yaml.Marshal(overlay)
	if err != nil {
		t.Fatalf("marshal overlay: %v", err)
	}
	path := filepath.Join(t.TempDir(), "customization.overlay.yaml")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write overlay: %v", err)
	}
	body, err := RenderCustomizationYAML(path)
	if err != nil {
		t.Fatalf("RenderCustomizationYAML: %v", err)
	}
	var doc WebsiteCustomization
	if err := yaml.Unmarshal(body, &doc); err != nil {
		t.Fatalf("round trip: %v", err)
	}

	stock, err := extpacks.DiscoverStockContent()
	if err != nil {
		t.Fatalf("discover stock: %v", err)
	}
	catalog := extpacks.Resolve(t.Context(), extpacks.ResolveInput{Packs: stock, Desired: extpacks.EmptyDesired()})
	manifests, _, err := workflowdef.LoadManifestsFromCatalog(catalog)
	if err != nil {
		t.Fatalf("load manifests: %v", err)
	}
	loaded := map[string]workflowdef.Manifest{}
	for _, m := range manifests {
		loaded[m.ID] = m
	}
	if len(doc.Workflows) != len(loaded) {
		t.Fatalf("projected %d workflows, engine loads %d", len(doc.Workflows), len(loaded))
	}
	for _, w := range doc.Workflows {
		m, ok := loaded[w.ID]
		if !ok {
			t.Errorf("projected workflow %q is not loaded by the engine", w.ID)
			continue
		}
		if w.UserFacing == (m.Attach.Policy == workflowdef.AttachPolicySessionCreate) || w.Trigger != m.Trigger {
			t.Errorf("workflow %q = %+v; engine attach %q trigger %q", w.ID, w, m.Attach.Policy, m.Trigger)
		}
	}

	for name, body := range map[string]string{
		"no layers":   "surfaces: [{id: s}]\n",
		"no surfaces": "layers: [{id: l}]\n",
		"malformed":   "layers: [",
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatalf("write overlay: %v", err)
		}
		if _, err := RenderCustomizationYAML(path); err == nil {
			t.Errorf("%s: overlay accepted", name)
		}
	}
	if _, err := RenderCustomizationYAML(filepath.Join(t.TempDir(), "absent.yaml")); err == nil {
		t.Fatal("missing overlay accepted")
	}
}
