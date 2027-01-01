package contract

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil/exposure"
	"github.com/lycaon/lycaon/internal/testutil/extstatetest"
	"github.com/lycaon/lycaon/internal/testutil/guidancetest"
	"github.com/lycaon/lycaon/internal/workflowvalidate"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// Tutorial fixtures mirror the published pack walkthrough.

func tutorialPackRoot(t *testing.T) string {
	t.Helper()
	return filepath.Join(contractcheck.RepoRoot(t), "lycaon", "config", "fixtures", "tutorial-pack")
}

func TestTutorialPackInventories(t *testing.T) {
	t.Parallel()
	root := tutorialPackRoot(t)
	man, err := extpacks.LoadManifest(root)
	contractcheck.FailErr(t, "load manifest", err)
	if man.ID != "acme/triage-lite" {
		t.Fatalf("pack id = %q want acme/triage-lite", man.ID)
	}
	if !extpacks.ManifestHostCompatible(man) {
		t.Fatalf("extension API %q is incompatible with host %s",
			man.Compatibility.ExtensionAPI, extpacks.ExtensionAPIVersion)
	}
	pc, err := extpacks.InventoryPack(extpacks.Pack{ID: man.ID, Root: extpacks.OnDisk(root)}, man)
	contractcheck.FailErr(t, "inventory pack", err)

	want := map[string]bool{
		"guidance/triage-lite-plan":          false,
		"policy/TRIAGE_LITE_WRITE_FORBIDDEN": false,
		"workflows/triage-lite":              false,
	}
	for _, u := range pc.Units {
		if _, ok := want[u.ID]; !ok {
			t.Fatalf("unexpected unit %q — the tutorial's file list is out of date", u.ID)
		}
		want[u.ID] = true
	}
	for id, seen := range want {
		if !seen {
			t.Fatalf("tutorial pack no longer provides unit %q", id)
		}
	}
}

func TestTutorialPackWorkflowValidates(t *testing.T) {
	t.Parallel()
	root := contractcheck.RepoRoot(t)
	manifest := filepath.Join(tutorialPackRoot(t), "workflows", "triage-lite", "workflow.yaml")
	diags, err := workflowvalidate.ValidateCatalog(t.Context(), workflowvalidate.CatalogValidateOptions{
		ConfigRoot: filepath.Join(root, "lycaon"),
		Mode:       workflowvalidate.ModePaths,
		Paths:      []string{manifest},
	})
	contractcheck.FailErr(t, "ValidateCatalog", err)
	if len(diags) > 0 {
		for _, d := range diags {
			t.Logf("%s [%s] %s", d.Field, d.Code, d.Message)
		}
		t.Fatalf("tutorial workflow produced %d diagnostics", len(diags))
	}
}

func TestTutorialPackRuleLoadsAndConforms(t *testing.T) {
	root := contractcheck.RepoRoot(t)
	packRoot := tutorialPackRoot(t)
	contractcheck.FailErr(t, "install catalog", anchorcatalog.InstallFile(
		filepath.Join(root, "lycaon", "config", "packs", "painted-wolf", "platform", "host", "anchors", "catalog.yaml")))

	schemaDir := filepath.Join(root, "schemas")
	contractcheck.FailErr(t, "install engine declaration", oar.InstallEngineDeclarationBundled(schemaDir))
	loader, err := oar.NewLoader(schemaDir)
	contractcheck.FailErr(t, "oar loader", err)
	rs, err := loader.LoadDir(extpacks.OnDisk(filepath.Join(packRoot, "policy")))
	contractcheck.FailErr(t, "load policy dir", err)
	rule, ok := rs.Get("TRIAGE_LITE_WRITE_FORBIDDEN")
	if !ok {
		t.Fatal("tutorial rule did not load")
	}
	if rule.Effect != "block" {
		t.Fatalf("rule effect = %q want block", rule.Effect)
	}

	// Both directions: the rule fires inside the workflow's posture and stays
	// quiet outside it. This pair is what the tutorial tells the reader to run.
	cr, err := oar.NewHostConformanceRunner(schemaDir, oar.InstalledEngineDeclaration())
	contractcheck.FailErr(t, "conformance runner", err)
	fixtures, err := oar.LoadFixturesDir(filepath.Join(packRoot, "conformance"))
	contractcheck.FailErr(t, "load fixtures", err)
	if len(fixtures) != 2 {
		t.Fatalf("tutorial conformance fixtures = %d want 2 (one firing, one not)", len(fixtures))
	}
	contractcheck.FailErr(t, "unique fixture ids", oar.ValidateUniqueFixtureIDs(fixtures))
	idx, err := oar.NewAdmittedRuleIndex(rs.All())
	contractcheck.FailErr(t, "index admitted rules", err)
	for _, fx := range fixtures {
		bound, _, err := idx.BindFixture(fx)
		contractcheck.FailErr(t, "bind fixture "+fx.ID, err)
		if err := cr.RunFixture(context.Background(), bound); err != nil {
			t.Errorf("%s: %v", fx.ID, err)
		}
	}
}

func TestTutorialPackConformanceDetectsYAMLRuleMutation(t *testing.T) {
	root := contractcheck.RepoRoot(t)
	contractcheck.FailErr(t, "install catalog", anchorcatalog.InstallFile(
		filepath.Join(root, "lycaon", "config", "packs", "painted-wolf", "platform", "host", "anchors", "catalog.yaml")))

	schemaDir := filepath.Join(root, "schemas")
	contractcheck.FailErr(t, "install engine declaration", oar.InstallEngineDeclarationBundled(schemaDir))
	loader, err := oar.NewLoader(schemaDir)
	contractcheck.FailErr(t, "oar loader", err)

	tmpPack := t.TempDir()
	copyPackTree(t, tutorialPackRoot(t), tmpPack)
	rulePath := filepath.Join(tmpPack, "policy", "TRIAGE_LITE_WRITE_FORBIDDEN.yaml")
	raw, err := os.ReadFile(rulePath)
	contractcheck.FailErr(t, "read tutorial rule", err)
	orig := `when: paintedwolf.operation == "write" && paintedwolf.session_posture == "spec"`
	mutated := strings.Replace(string(raw), orig, `when: 'false'`, 1)
	if mutated == string(raw) {
		t.Fatal("expected tutorial rule to contain original when predicate")
	}
	contractcheck.FailErr(t, "write mutated tutorial rule", os.WriteFile(rulePath, []byte(mutated), 0o600))

	rs, err := loader.LoadDir(extpacks.OnDisk(filepath.Join(tmpPack, "policy")))
	contractcheck.FailErr(t, "load mutated policy dir", err)
	cr, err := oar.NewHostConformanceRunner(schemaDir, oar.InstalledEngineDeclaration())
	contractcheck.FailErr(t, "conformance runner", err)
	fixtures, err := oar.LoadFixturesDir(filepath.Join(tmpPack, "conformance"))
	contractcheck.FailErr(t, "load fixtures", err)
	idx, err := oar.NewAdmittedRuleIndex(rs.All())
	contractcheck.FailErr(t, "index mutated rules", err)

	failed := map[string]error{}
	for _, fx := range fixtures {
		bound, _, err := idx.BindFixture(fx)
		contractcheck.FailErr(t, "bind fixture "+fx.ID, err)
		if err := cr.RunFixture(context.Background(), bound); err != nil {
			failed[fx.ID] = err
		}
	}
	if _, ok := failed["write-blocked"]; !ok {
		t.Fatalf("expected write-blocked to fail after YAML-only predicate mutation, got failures=%v", failed)
	}
	if err, ok := failed["write-allowed-outside-spec"]; ok {
		t.Fatalf("expected write-allowed-outside-spec to pass under when: false, got %v", err)
	}
}

func copyPackTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.Walk(src, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o750)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o600)
	})
	contractcheck.FailErr(t, "copy pack tree", err)
}

func TestTutorialPackRuleCopyRenders(t *testing.T) {
	packRoot := tutorialPackRoot(t)
	cfg, err := guidance.LoadHintConfig(extpacks.OnDisk(filepath.Join(packRoot, "policy")))
	contractcheck.FailErr(t, "load rule copy", err)
	contractcheck.FailErr(t, "validate hint config", guidancetest.ValidateHints(cfg))
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(engine))
	formatter := guidance.NewStaticRejectFormatter(cfg)

	entry, ok := cfg.HintCodes["TRIAGE_LITE_WRITE_FORBIDDEN"]
	if !ok {
		t.Fatal("tutorial rule is missing from the rendered copy registry")
	}
	if len(entry.Scenarios) == 0 {
		t.Fatal("tutorial rule ships no scenarios — the tutorial teaches writing them")
	}
	for _, sc := range entry.Scenarios {
		_, err := formatter.Format(t.Context(), "TRIAGE_LITE_WRITE_FORBIDDEN", guidance.ScenarioVars(entry, sc))
		contractcheck.FailErr(t, "format reject", err)
	}
}

func TestTutorialPackGuidanceTemplateRenders(t *testing.T) {
	// Templates resolve as pack units, so the tutorial's guidance file is
	// reachable only once the pack is installed, and the ref carries its
	// guidance/ prefix.
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	extstatetest.InstallPack(t, extstatetest.DeviceScope(), "path:"+tutorialPackRoot(t), "", "")

	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	out, err := engine.Render(context.Background(), "guidance/triage-lite-plan", map[string]any{})
	contractcheck.FailErr(t, "render guidance template", err)
	if strings.TrimSpace(out) == "" {
		t.Fatal("tutorial inject template rendered empty")
	}
	for _, leak := range []string{"{%", "{{"} {
		exposure.Absent(t, out, leak)
	}
}
