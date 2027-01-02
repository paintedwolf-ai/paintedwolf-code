package website

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/vocabulary"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflowdiag"
	"github.com/lycaon/lycaon/pkg/api"
	"gopkg.in/yaml.v3"
)

// completeSDKOverlay supplies prose for every engine id, so a merge against the
// real catalog succeeds; tests mutate it to prove drift fails closed.
func completeSDKOverlay(t *testing.T, moduleRoot string) *SDKOverlay {
	t.Helper()
	overlay := &SDKOverlay{
		Gates:                map[string]SDKOverlayEntry{},
		UnitKinds:            map[string]SDKOverlayUnitKind{},
		Packs:                map[string]SDKOverlayEntry{},
		ExtensionDiagnostics: map[string]SDKOverlayEntry{},
		OARFacts:             map[string]SDKOverlayEntry{},
		OARFunctions:         map[string]SDKOverlayEntry{},
		Surfaces:             map[string]SDKOverlayEntry{},
		WorkflowManifest:     map[string]SDKOverlayEntry{},
	}
	surfaces, err := loadCoordinatorSurfaces(moduleRoot)
	if err != nil {
		t.Fatalf("load coordinator surfaces: %v", err)
	}
	for _, s := range surfaces {
		overlay.Surfaces[s.ID] = SDKOverlayEntry{Description: "surface " + s.ID}
	}
	for _, f := range workflowdef.ManifestFieldInventory() {
		overlay.WorkflowManifest[f.Path] = SDKOverlayEntry{Description: "field " + f.Path}
	}
	static, prefixes, _, err := publicGateKit()
	if err != nil {
		t.Fatalf("gate kit: %v", err)
	}
	for _, id := range append(append([]string(nil), static...), prefixes...) {
		overlay.Gates[id] = SDKOverlayEntry{Description: "gate " + id}
	}
	for _, id := range extpacks.UnitKindRoots() {
		overlay.UnitKinds[id] = SDKOverlayUnitKind{UnitIDForm: id + "/<name>", Description: "kind " + id}
	}
	stock, err := extpacks.DiscoverStockContent()
	if err != nil {
		t.Fatalf("discover stock: %v", err)
	}
	for _, pc := range stock {
		overlay.Packs[pc.Manifest.ID] = SDKOverlayEntry{Description: "pack " + pc.Manifest.ID}
	}
	for _, code := range extpacks.AllDiagnosticCodes() {
		overlay.ExtensionDiagnostics[code] = SDKOverlayEntry{Description: "diag " + code}
	}
	for _, f := range oar.FactCatalogue() {
		overlay.OARFacts[f.Name] = SDKOverlayEntry{Description: "fact " + f.Name}
	}
	for _, f := range oar.ObservationFunctionCatalogue() {
		overlay.OARFunctions[f.Name] = SDKOverlayEntry{Description: "fn " + f.Name}
	}
	return overlay
}

func mergeComplete(t *testing.T) (*WebsiteSDK, string) {
	t.Helper()
	root := configlayout.FindModuleRoot()
	out, err := MergeSDK(root, completeSDKOverlay(t, root))
	if err != nil {
		t.Fatalf("MergeSDK: %v", err)
	}
	return out, root
}

// The published gate kit says what workflow validation does: listed gates pass
// in a project overlay and bundled-only leaves are refused there.
func TestGateKitMatchesOverlayValidation(t *testing.T) {
	out, _ := mergeComplete(t)
	sample := func(id string) string {
		if strings.HasSuffix(id, ":") {
			return id + "x"
		}
		return id
	}
	completionForms := map[string]bool{
		vocabulary.CompleteWhenGatesSatisfied: true,
		vocabulary.CompleteWhenGateSatisfied:  true,
	}
	var usable []SDKGate
	usable = append(usable, out.GateKit.Static...)
	usable = append(usable, out.GateKit.Parameterized...)
	if len(usable) == 0 || len(out.GateKit.BundledOnly) == 0 {
		t.Fatalf("gate kit partitions are empty: %+v", out.GateKit)
	}
	for _, gate := range usable {
		if completionForms[gate.ID] {
			continue
		}
		if diags := workflowdiag.PredicateLeaf("f", sample(gate.ID), vocabulary.IsPredicate, true, false); len(diags) != 0 {
			t.Errorf("overlay gate %q is refused in an overlay: %+v", gate.ID, diags)
		}
	}
	for _, id := range out.GateKit.BundledOnly {
		diags := workflowdiag.PredicateLeaf("f", sample(id), vocabulary.IsPredicate, true, false)
		if len(diags) != 1 || diags[0].Code != "domain_leaf_on_overlay" {
			t.Errorf("bundled-only gate %q in an overlay: %+v", id, diags)
		}
		if diags := workflowdiag.PredicateLeaf("f", sample(id), vocabulary.IsPredicate, false, false); len(diags) != 0 {
			t.Errorf("bundled-only gate %q is refused in a bundled workflow: %+v", id, diags)
		}
	}
}

func TestMergeSDKProjectsEveryEngineVocabulary(t *testing.T) {
	out, root := mergeComplete(t)
	if len(out.UnitKinds) != len(extpacks.UnitKindRoots()) {
		t.Fatalf("unit kinds = %d want %d", len(out.UnitKinds), len(extpacks.UnitKindRoots()))
	}
	scopes := map[string]bool{"shared": true, "additive": true, "device_only": true}
	for _, kind := range out.UnitKinds {
		if !scopes[kind.ProjectScope] {
			t.Errorf("unit kind %q project_scope = %q", kind.ID, kind.ProjectScope)
		}
		if kind.Ownable == extpacks.ProviderScoped(kind.ID) {
			t.Errorf("unit kind %q ownable = %v", kind.ID, kind.Ownable)
		}
	}
	if len(out.Packs) == 0 {
		t.Fatal("no stock packs")
	}
	if len(out.WorkflowDiagnostics) != len(workflowdiag.AllCodes()) {
		t.Fatalf("workflow diagnostics = %d want %d", len(out.WorkflowDiagnostics), len(workflowdiag.AllCodes()))
	}
	for _, d := range out.WorkflowDiagnostics {
		if strings.TrimSpace(d.Message) == "" {
			t.Errorf("workflow diagnostic %q has no message", d.Code)
		}
	}
	if len(out.ExtensionDiagnostics) != len(extpacks.AllDiagnosticCodes()) {
		t.Fatalf("extension diagnostics = %d want %d", len(out.ExtensionDiagnostics), len(extpacks.AllDiagnosticCodes()))
	}
	for _, d := range out.ExtensionDiagnostics {
		if d.Severity != string(extpacks.SeverityForCode(d.Code)) {
			t.Errorf("extension diagnostic %q severity = %q", d.Code, d.Severity)
		}
	}
	if len(out.OAR.Facts) != len(oar.FactCatalogue()) || len(out.OAR.Functions) != len(oar.ObservationFunctionCatalogue()) {
		t.Fatalf("OAR facts/functions = %d/%d", len(out.OAR.Facts), len(out.OAR.Functions))
	}
	if want := nativeToolManifestCount(t, root); len(out.Tools) != want {
		t.Fatalf("native tools = %d want %d", len(out.Tools), want)
	}
	for _, tool := range out.Tools {
		if strings.TrimSpace(tool.Description) == "" || strings.TrimSpace(tool.Family) == "" {
			t.Errorf("tool %q projected without family or description", tool.Name)
		}
	}
	if len(out.Anchors) == 0 || len(out.Surfaces) == 0 {
		t.Fatalf("anchors/surfaces = %d/%d", len(out.Anchors), len(out.Surfaces))
	}
	inventory := workflowdef.ManifestFieldInventory()
	if len(out.WorkflowManifest) != len(inventory) {
		t.Fatalf("workflow manifest fields = %d want %d", len(out.WorkflowManifest), len(inventory))
	}
	for i, f := range inventory {
		if out.WorkflowManifest[i].Path != f.Path {
			t.Fatalf("field[%d] = %q want %q (inventory order)", i, out.WorkflowManifest[i].Path, f.Path)
		}
	}
	postures := api.AllSessionPostureValues()
	if len(out.Postures) != len(postures) {
		t.Fatalf("postures = %d want %d", len(out.Postures), len(postures))
	}
	for i, p := range postures {
		if out.Postures[i].ID != string(p) {
			t.Fatalf("posture[%d] = %q want %q (declaration order)", i, out.Postures[i].ID, p)
		}
	}
}

// nativeToolManifestCount counts manifest ids independently of the loader.
func nativeToolManifestCount(t *testing.T, moduleRoot string) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(moduleRoot, "config", "packs", "painted-wolf", "platform", "tools", "native-tools.yaml"))
	if err != nil {
		t.Fatalf("read native tool manifest: %v", err)
	}
	var doc struct {
		Native map[string][]string `yaml:"native"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatalf("parse native tool manifest: %v", err)
	}
	total := 0
	for _, ids := range doc.Native {
		total += len(ids)
	}
	return total
}

// Each engine vocabulary fails closed in both directions: an engine id with no
// prose, and prose for an id the engine does not ship.
func TestMergeSDKRejectsOverlayDrift(t *testing.T) {
	root := configlayout.FindModuleRoot()
	firstKey := func(t *testing.T, m map[string]SDKOverlayEntry) string {
		t.Helper()
		for k := range m {
			return k
		}
		t.Fatal("empty overlay section")
		return ""
	}
	sections := map[string]func(*SDKOverlay) map[string]SDKOverlayEntry{
		"gates":                 func(o *SDKOverlay) map[string]SDKOverlayEntry { return o.Gates },
		"packs":                 func(o *SDKOverlay) map[string]SDKOverlayEntry { return o.Packs },
		"extension_diagnostics": func(o *SDKOverlay) map[string]SDKOverlayEntry { return o.ExtensionDiagnostics },
		"oar_facts":             func(o *SDKOverlay) map[string]SDKOverlayEntry { return o.OARFacts },
		"oar_functions":         func(o *SDKOverlay) map[string]SDKOverlayEntry { return o.OARFunctions },
		"surfaces":              func(o *SDKOverlay) map[string]SDKOverlayEntry { return o.Surfaces },
		"workflow_manifest":     func(o *SDKOverlay) map[string]SDKOverlayEntry { return o.WorkflowManifest },
	}
	for name, section := range sections {
		t.Run(name+"/missing", func(t *testing.T) {
			overlay := completeSDKOverlay(t, root)
			id := firstKey(t, section(overlay))
			delete(section(overlay), id)
			if _, err := MergeSDK(root, overlay); err == nil || !strings.Contains(err.Error(), id) {
				t.Fatalf("missing prose for %q: %v", id, err)
			}
		})
		t.Run(name+"/stale", func(t *testing.T) {
			overlay := completeSDKOverlay(t, root)
			section(overlay)["absent/engine-id"] = SDKOverlayEntry{Description: "stale"}
			if _, err := MergeSDK(root, overlay); err == nil || !strings.Contains(err.Error(), "absent/engine-id") {
				t.Fatalf("stale prose accepted: %v", err)
			}
		})
	}
	t.Run("unit_kinds", func(t *testing.T) {
		kind := extpacks.UnitKindRoots()[0]
		for _, entry := range []SDKOverlayUnitKind{{Description: "no id form"}, {UnitIDForm: "x"}} {
			overlay := completeSDKOverlay(t, root)
			overlay.UnitKinds[kind] = entry
			if _, err := MergeSDK(root, overlay); err == nil || !strings.Contains(err.Error(), kind) {
				t.Fatalf("incomplete unit kind %+v accepted: %v", entry, err)
			}
		}
		overlay := completeSDKOverlay(t, root)
		overlay.UnitKinds["absent/kind"] = SDKOverlayUnitKind{UnitIDForm: "x", Description: "stale"}
		if _, err := MergeSDK(root, overlay); err == nil || !strings.Contains(err.Error(), "absent/kind") {
			t.Fatalf("stale unit kind accepted: %v", err)
		}
	})
	t.Run("every drifted row in one report", func(t *testing.T) {
		overlay := completeSDKOverlay(t, root)
		fact, gate := firstKey(t, overlay.OARFacts), firstKey(t, overlay.Gates)
		delete(overlay.OARFacts, fact)
		delete(overlay.Gates, gate)
		overlay.Packs["absent/pack"] = SDKOverlayEntry{Description: "stale"}
		_, err := MergeSDK(root, overlay)
		for _, id := range []string{fact, gate, "absent/pack"} {
			if err == nil || !strings.Contains(err.Error(), strconv.Quote(id)) {
				t.Errorf("report omits %q: %v", id, err)
			}
		}
	})
	if _, err := MergeSDK(root, nil); err == nil {
		t.Fatal("nil overlay accepted")
	}
}

// The tutorial page renders the fixture's bytes, manifest first, matching an
// independent walk of the fixture directory.
func TestMergeSDKProjectsTutorialPackBytes(t *testing.T) {
	out, root := mergeComplete(t)
	fixtureRoot := filepath.Join(root, "config", "fixtures", "tutorial-pack")
	var wantPaths []string
	if err := filepath.WalkDir(fixtureRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(fixtureRoot, path)
		if err != nil {
			return err
		}
		wantPaths = append(wantPaths, filepath.ToSlash(rel))
		return nil
	}); err != nil {
		t.Fatalf("walk tutorial fixture: %v", err)
	}
	slices.SortFunc(wantPaths, func(a, b string) int {
		if a == "extension.yaml" {
			return -1
		}
		if b == "extension.yaml" {
			return 1
		}
		return strings.Compare(a, b)
	})
	if len(wantPaths) == 0 || wantPaths[0] != "extension.yaml" {
		t.Fatalf("tutorial fixture walk = %v, want non-empty with extension.yaml first", wantPaths)
	}
	gotPaths := make([]string, len(out.Tutorial))
	for i, f := range out.Tutorial {
		gotPaths[i] = f.Path
	}
	if !slices.Equal(gotPaths, wantPaths) {
		t.Fatalf("tutorial paths = %v, want %v", gotPaths, wantPaths)
	}
	for _, f := range out.Tutorial {
		want, err := os.ReadFile(filepath.Join(fixtureRoot, filepath.FromSlash(f.Path)))
		if err != nil || string(want) != f.Body {
			t.Errorf("tutorial file %q diverges from the fixture: %v", f.Path, err)
		}
	}
	if _, err := loadTutorialPack(t.TempDir()); err == nil {
		t.Fatal("missing tutorial pack accepted")
	}
	empty := t.TempDir()
	if err := os.MkdirAll(filepath.Join(empty, "config", "fixtures", "tutorial-pack"), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if _, err := loadTutorialPack(empty); err == nil {
		t.Fatal("empty tutorial pack accepted")
	}
	writeModuleFile(t, empty, "config/fixtures/tutorial-pack/extension.yaml", " \n")
	if _, err := loadTutorialPack(empty); err == nil {
		t.Fatal("blank tutorial file accepted")
	}
}

func writeModuleFile(t *testing.T, root, rel, body string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", rel, err)
	}
}

// Engine catalogs that would publish a row without copy fail the projection.
func TestCatalogLoadersRejectIncompleteRows(t *testing.T) {
	const host = "config/packs/painted-wolf/platform/host/"
	const tools = "config/packs/painted-wolf/platform/tools/"
	loadTools := func(root string) error { _, err := loadNativeToolCatalog(root); return err }
	loadAnchors := func(root string) error { _, err := loadAnchorCatalog(root); return err }
	loadPostures := func(root string) error { _, err := loadPostureCatalog(root); return err }
	loadSurfaces := func(root string) error { _, err := loadCoordinatorSurfaces(root); return err }
	cases := map[string]struct {
		files map[string]string
		load  func(root string) error
	}{
		"tool without schema copy": {
			files: map[string]string{
				tools + "native-tools.yaml": "native:\n  files:\n    - read\n    - absent\n",
				tools + "schemas/read.yaml": "description: Read a file.\n",
			},
			load: loadTools,
		},
		"tool listed twice": {
			files: map[string]string{
				tools + "native-tools.yaml": "native:\n  a:\n    - read\n  b:\n    - read\n",
				tools + "schemas/read.yaml": "description: Read a file.\n",
			},
			load: loadTools,
		},
		"empty tool manifest": {
			files: map[string]string{tools + "native-tools.yaml": "native: {}\n"},
			load:  loadTools,
		},
		"tool manifest without schema units": {
			files: map[string]string{tools + "native-tools.yaml": "native:\n  a:\n    - read\n"},
			load:  loadTools,
		},
		"anchor without description": {
			files: map[string]string{host + "anchors/catalog.yaml": "anchors:\n  - {id: a, title: A, trigger_class: t, surface: s}\n"},
			load:  loadAnchors,
		},
		"anchor without id": {
			files: map[string]string{host + "anchors/catalog.yaml": "anchors:\n  - {title: A, description: D, trigger_class: t, surface: s}\n"},
			load:  loadAnchors,
		},
		"anchor declared twice": {
			files: map[string]string{host + "anchors/catalog.yaml": "anchors:\n" +
				"  - {id: a, title: A, description: D, trigger_class: t, surface: s}\n" +
				"  - {id: a, title: A, description: D, trigger_class: t, surface: s}\n"},
			load: loadAnchors,
		},
		"no anchors": {
			files: map[string]string{host + "anchors/catalog.yaml": "anchors: []\n"},
			load:  loadAnchors,
		},
		"posture without description": {
			files: map[string]string{host + "session-postures.yaml": "postures:\n  spec:\n    label: Spec\n"},
			load:  loadPostures,
		},
		"no postures": {
			files: map[string]string{host + "session-postures.yaml": "postures: {}\n"},
			load:  loadPostures,
		},
		"surface without floor": {
			files: map[string]string{host + "coordinator-surfaces.yaml": "a:\n  loadable: [read]\n"},
			load:  loadSurfaces,
		},
		"surfaces not a mapping": {
			files: map[string]string{host + "coordinator-surfaces.yaml": "- a\n"},
			load:  loadSurfaces,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			for rel, body := range tc.files {
				writeModuleFile(t, root, rel, body)
			}
			if err := tc.load(root); err == nil {
				t.Fatal("incomplete catalog accepted")
			}
		})
	}
	for name, load := range map[string]func(string) error{
		"tools":     loadTools,
		"anchors":   loadAnchors,
		"postures":  loadPostures,
		"surfaces":  loadSurfaces,
		"diag copy": func(root string) error { _, err := loadWorkflowDiagCopy(root); return err },
	} {
		if err := load(t.TempDir()); err == nil {
			t.Errorf("%s: missing catalog accepted", name)
		}
	}
}

func TestRenderSDKYAMLRoundTrips(t *testing.T) {
	root := configlayout.FindModuleRoot()
	raw, err := yaml.Marshal(completeSDKOverlay(t, root))
	if err != nil {
		t.Fatalf("marshal overlay: %v", err)
	}
	path := filepath.Join(t.TempDir(), "sdk.overlay.yaml")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write overlay: %v", err)
	}
	body, err := RenderSDKYAML(root, path)
	if err != nil {
		t.Fatalf("RenderSDKYAML: %v", err)
	}
	if !strings.HasPrefix(string(body), sdkGeneratedHeader) {
		t.Fatal("missing generated header")
	}
	var round WebsiteSDK
	if err := yaml.Unmarshal(body, &round); err != nil {
		t.Fatalf("round-trip unmarshal: %v", err)
	}
	want, _ := mergeComplete(t)
	if len(round.GateKit.Static) != len(want.GateKit.Static) || len(round.OAR.Facts) != len(want.OAR.Facts) ||
		len(round.Tools) != len(want.Tools) || len(round.Tutorial) != len(want.Tutorial) {
		t.Fatal("round trip lost projected rows")
	}
	if _, err := RenderSDKYAML(root, filepath.Join(t.TempDir(), "absent.yaml")); err == nil {
		t.Fatal("missing overlay accepted")
	}
	if err := os.WriteFile(path, []byte("gates: ["), 0o600); err != nil {
		t.Fatalf("write overlay: %v", err)
	}
	if _, err := RenderSDKYAML(root, path); err == nil {
		t.Fatal("malformed overlay accepted")
	}
}
