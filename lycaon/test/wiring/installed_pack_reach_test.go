package wiring

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/contribution"
	"github.com/lycaon/lycaon/internal/extensionstate"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extstatetest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/usernotice"
	workflowcatalog "github.com/lycaon/lycaon/internal/workflow/catalog"
	"gopkg.in/yaml.v3"
)

var reachInstalledExamplePacks = []string{
	"house-rules",
	"docs-writer",
	"team-flow",
	"tracker-facts",
	"credential-recognition",
	"onboarding-copy",
	"editor-surface",
}

// tool-voice intentionally collides with stock tools/operation-schemas/wc and
// is installed and resolved in TestToolVoiceOperationSchemaConflictAndResolution.
const collisionExamplePack = "tool-voice"

func examplePackDir(t *testing.T, name string) string {
	t.Helper()
	return filepath.Join(configlayout.FindModuleRoot(), "config", "fixtures", "example-packs", name)
}

func TestInstalledPacksReachEngines(t *testing.T) {
	packDirs := make([]string, 0, len(reachInstalledExamplePacks))
	for _, name := range reachInstalledExamplePacks {
		packDirs = append(packDirs, examplePackDir(t, name))
	}
	h := BuildForTest(t,
		WithoutCoordinatorLoop(),
		WithInstalledPack(packDirs...),
	)
	ctx := context.Background()
	cat := extpacks.Active()
	if cat == nil {
		t.Fatal("app.Build installed no effective catalog")
	}
	t.Run("host/credential-slots → recognition inspector", func(t *testing.T) {
		view := h.Sessions.Manager.Catalog.DeviceView(ctx)
		if view == nil || view.CredentialSlots == nil {
			t.Fatal("device view has no credential recognition")
		}
		for tool, args := range map[string]map[string]any{
			"external":      {"SERVICE_ACCESS_VALUE": "fixture"},
			"service_apply": {"document": "SERVICE_ACCESS_VALUE=fixture"},
			"command":       {"command": "servicectl --create -x fixture"},
		} {
			if hits := view.CredentialSlots.Inspect(tool, args); len(hits) != 1 {
				t.Errorf("installed recognition did not reach %s: %d candidates", tool, len(hits))
			}
		}
	})

	t.Run("approvals/rules → approval catalog", func(t *testing.T) {
		rules, _, err := extpacks.LoadEffectiveApprovalRules(cat)
		testutil.FailErr(t, "load approval rules", err)
		for _, r := range rules {
			if r.UnitID == "approvals/rules/generated-ts" {
				return
			}
		}
		t.Fatalf("example/house-rules ships approvals/rules/generated-ts; catalog has %d rules without it", len(rules))
	})

	t.Run("agents → spawn registry", func(t *testing.T) {
		if _, err := h.AgentRegistry.Get("example-docs-writer"); err != nil {
			t.Fatalf("example/docs-writer ships agents/example-docs-writer and it is not spawnable: %v", err)
		}
	})

	// Spawnable is not enough. Without the pack's persona row the agent renders
	// its template body alone, which never names how a leg finishes.
	t.Run("agents/prompts/_persona-contract → rendered persona", func(t *testing.T) {
		engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configlayout.FindModuleRoot()}).
			WithEffectiveCatalog(cat)
		reader, err := prompts.DeclaredReader(cat, "example-docs-writer")
		testutil.FailErr(t, "declared reader for pack agent", err)
		body, err := prompts.RenderPersona(ctx, engine, "example-docs-writer", reader, map[string]any{})
		testutil.FailErr(t, "render pack agent persona", err)
		for _, want := range []string{"complete_leg", "Example Docs Writer"} {
			if !strings.Contains(body, want) {
				t.Fatalf("rendered persona omits %q; pack agents get the worker protocol through their persona row", want)
			}
		}
	})

	// The docs writer edits files through command alone.
	t.Run("agents + tools/profiles → file-changing worker", func(t *testing.T) {
		for agent, want := range map[string]bool{"example-docs-writer": true, "code-reviewer": false} {
			if got := conditions.NamedAgentChangesFiles(toolcontract.ToolTask, map[string]any{"agent_type": agent}); got != want {
				t.Errorf("%s changes files = %t, want %t", agent, got, want)
			}
		}
	})

	t.Run("tools/profiles → sandbox", func(t *testing.T) {
		profiles, err := sandbox.LoadToolProfilesWithCatalog(cat)
		testutil.FailErr(t, "load tool profiles", err)
		var docsProfile *sandbox.ToolProfile
		for i := range profiles {
			if profiles[i].ID == "example_docs_only" {
				docsProfile = &profiles[i]
				break
			}
		}
		if docsProfile == nil {
			t.Fatalf("example/docs-writer ships tools/profiles/example_docs_only; sandbox has %d profiles without it", len(profiles))
		}
		readOnly, err := toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
		testutil.FailErr(t, "read_only command effect", err)
		mutation, err := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
		testutil.FailErr(t, "mutation command effect", err)
		externalExec, err := toolcontract.NewCommandEffects(toolcontract.CommandExternalExec)
		testutil.FailErr(t, "external_exec command effect", err)
		if !docsProfile.CommandEffects.Allows(readOnly) ||
			!docsProfile.CommandEffects.Allows(mutation) ||
			docsProfile.CommandEffects.Allows(externalExec) {
			t.Fatalf("example_docs_only command_effects = %+v, want read_only+mutation without external_exec", docsProfile.CommandEffects)
		}
		boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true}, profiles)
		if err := boundary.AssertToolAllowed(ctx, "example_docs_only", "command", sandbox.ToolAccessAll); err != nil {
			t.Fatalf("example_docs_only should allow command tool: %v", err)
		}
		for _, denied := range []string{"git_commit", "git_restore", "delete"} {
			if err := boundary.AssertToolAllowed(ctx, "example_docs_only", denied, sandbox.ToolAccessAll); err == nil {
				t.Fatalf("example_docs_only should deny tool %q", denied)
			}
		}
		projectDir := t.TempDir()
		for _, rel := range []string{"docs/guide.md", "src/app.go"} {
			if err := boundary.AssertWriteScope(ctx, projectDir, rel, "example_docs_only"); err != nil {
				t.Fatalf("example_docs_only sets no write_scope so in-project path %q should pass boundary: %v", rel, err)
			}
		}
		if err := boundary.AssertWriteScope(ctx, projectDir, "../outside.md", "example_docs_only"); err == nil {
			t.Fatal("example_docs_only must reject out-of-project write traversal")
		}
	})

	t.Run("workflows → manifest resolver", func(t *testing.T) {
		resolver := workflowcatalog.Resolver{
			CatalogFor: func(context.Context, string, string) *extpacks.EffectiveCatalog { return cat },
		}
		reg, _, err := resolver.Resolve(ctx, "", "")
		testutil.FailErr(t, "resolve workflow manifests", err)
		for _, m := range reg.All() {
			if m.ID == "example-triage" {
				return
			}
		}
		t.Fatalf("example/team-flow ships workflows/example-triage; resolver returned %d manifests without it", len(reg.All()))
	})

	t.Run("workflows/_topologies → orchestrator", func(t *testing.T) {
		// The workflow above binds this topology. An unreachable one fails the run
		// at start with topology_missing rather than at load, so the resolved path
		// itself is asserted.
		spec, err := orchestration.TopologySpecForID(cat, "example-triage-sweep")
		testutil.FailErr(t, "load topology from installed pack", err)
		if spec.ID != "example-triage-sweep" {
			t.Fatalf("topology id = %q", spec.ID)
		}
		source, ok := cat.UnitPath(extpacks.TopologyUnitID(spec.ID))
		if !ok {
			t.Fatal("missing topology source in effective catalog")
		}
		path := filepath.ToSlash(source.String())
		if !strings.Contains(path, "example-packs/team-flow") {
			t.Fatalf("topology resolved to %q, want the installed pack's own file", path)
		}
	})

	t.Run("guidance + shared/partials → prompt layer", func(t *testing.T) {
		layout := prompts.BundledLayout{}
		_, at, err := layout.ReadBundled("guidance/example-house-style")
		testutil.FailErr(t, "resolve guidance ref", err)
		if path := filepath.ToSlash(at.String()); !strings.Contains(path, "example-packs/onboarding-copy") {
			t.Fatalf("guidance ref resolved to %q, want the installed pack's own file", path)
		}
		// The template {% include %}s a partial the same pack ships, so this also
		// covers shared/. A dropped partial fails the render rather than rendering empty.
		_, partialAt, err := layout.ReadBundled("partials/example-evidence-first")
		testutil.FailErr(t, "resolve partial ref", err)
		if partial := filepath.ToSlash(partialAt.String()); !strings.Contains(partial, "example-packs/onboarding-copy") {
			t.Fatalf("partial resolved to %q, want the installed pack's own file", partial)
		}
	})

	t.Run("mcp_bindings → fact catalogue", func(t *testing.T) {
		bindings, diags, err := extpacks.LoadEffectiveBindings(cat)
		testutil.FailErr(t, "load mcp bindings", err)
		for _, b := range bindings {
			if b.ID == "example_issue" {
				return
			}
		}
		t.Fatalf("example/tracker-facts ships mcp_bindings/example_issue; loaded %d bindings without it (diags=%v)", len(bindings), diags)
	})

	t.Run("host/user-notices → notice catalog", func(t *testing.T) {
		cfg, err := usernotice.LoadEffectiveUserNotices(cat)
		testutil.FailErr(t, "load user notices", err)
		if _, ok := cfg.UserNotices["EXAMPLE_ONBOARDING_INCOMPLETE"]; !ok {
			t.Fatalf("example/onboarding-copy ships host/user-notices/EXAMPLE_ONBOARDING_INCOMPLETE; catalog has %d codes without it", len(cfg.UserNotices))
		}
	})

	// The contribution kinds reach Den through the compiled set, so this asks
	// the same object the frame projects from — including the configuration
	// value in force, which is what a pack reads about itself.
	t.Run("contributions/* → compiled set", func(t *testing.T) {
		view := h.Sessions.Manager.Catalog.DeviceView(ctx)
		if view == nil || view.Contributions == nil {
			t.Fatal("device view carries no compiled contribution set")
		}
		set := view.Contributions
		for _, id := range []string{
			"example/editor-surface:summarize-selection",
			"example/editor-surface:read-tracker-issue",
			"example/editor-surface:perform-create-issue",
			"example/editor-surface:summarize",
			"example/editor-surface:key-summarize-selection",
			"example/editor-surface:editor-context-summarize",
			"example/editor-surface:offer-summarize",
			"example/editor-surface:tracker",
			"example/editor-surface:issues",
			"example/editor-surface:create-issue",
			"example/editor-surface:example-slate",
		} {
			parsed, err := contribution.ParseID(id)
			testutil.FailErr(t, "parse contribution id", err)
			if _, ok := set.Unit(parsed); !ok {
				t.Errorf("example/editor-surface declares %s; the compiled set does not hold it", id)
			}
		}
		// Unset in desired state, so the value in force is the declared default.
		var offer contribution.ConfigurationSetting
		for _, setting := range set.Settings() {
			if setting.Property.ID == "example/editor-surface:offer-summarize" {
				offer = setting
			}
		}
		if offer.Value != true || !offer.Default {
			t.Fatalf("configuration setting = %+v, want the declared default in force", offer)
		}
		if own := set.SettingsForPack("example/editor-surface"); own["offer-summarize"] != true {
			t.Fatalf("pack-scoped settings = %+v, want its own value", own)
		}
	})
	t.Run("all shipped example packs exercised", func(t *testing.T) {
		root := filepath.Join(configlayout.FindModuleRoot(), "config", "fixtures", "example-packs")
		entries, err := os.ReadDir(root)
		testutil.FailErr(t, "read example-packs dir", err)
		onDisk := make(map[string]bool)
		for _, ent := range entries {
			if ent.IsDir() {
				onDisk[ent.Name()] = true
			}
		}
		exercised := make(map[string]bool, len(reachInstalledExamplePacks)+1)
		for _, name := range reachInstalledExamplePacks {
			exercised[name] = true
		}
		exercised[collisionExamplePack] = true
		for name := range onDisk {
			if !exercised[name] {
				t.Errorf("shipped example pack %q is not exercised by installed_pack_reach_test.go", name)
			}
		}
		for name := range exercised {
			if !onDisk[name] {
				t.Errorf("exercised example pack %q does not exist under %s", name, root)
			}
		}
	})
}

// Mixed providers without an explicit selection disable the unit.
func TestInstalledPackOverrideStaysOffWithoutOwn(t *testing.T) {
	h := BuildForTest(t, WithInstalledPack(examplePackDir(t, "onboarding-copy")))
	cat := extpacks.Active()
	if cat == nil {
		t.Fatal("app.Build installed no effective catalog")
	}
	_ = h

	const unitID = "approvals/git_commit/explain"
	if cat.HasLoaded(unitID) {
		t.Fatalf("%s has two providers (stock + example/onboarding-copy) and no own — it must not load", unitID)
	}
	if got := len(cat.InspectContributions(unitID)); got != 2 {
		t.Fatalf("expected 2 providers for %s, got %d — the fixture no longer collides with stock", unitID, got)
	}
}

// example/tool-voice overrides the stock wc operation schema: it collides until
// selected via own, then reaches LoadEffectiveRegistrySchemas while remaining
// distinct from top-level LoadEffectiveToolSchemas.
func TestToolVoiceOperationSchemaConflictAndResolution(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	ctx := context.Background()
	const unitID = "tools/operation-schemas/wc"

	extstatetest.InstallPack(t, extstatetest.DeviceScope(), "path:"+examplePackDir(t, collisionExamplePack), "", "")
	cat, err := extpacks.ApplyCatalog(ctx, nil, nil)
	testutil.FailErr(t, "ApplyCatalog before own", err)
	if cat.HasLoaded(unitID) {
		t.Fatalf("%s has two providers (stock + example/tool-voice) and no own — it must not load", unitID)
	}
	if got := len(cat.InspectContributions(unitID)); got != 2 {
		t.Fatalf("expected 2 providers for %s, got %d", unitID, got)
	}

	packID := "example/" + collisionExamplePack
	extstatetest.Apply(t, extstatetest.Owner(t), extstatetest.DeviceScope(), extensionstate.SetUnitOwnOp{
		UnitID: unitID,
		PackID: &packID,
	})
	resolved, err := extpacks.ApplyCatalog(ctx, nil, nil)
	testutil.FailErr(t, "ApplyCatalog after own", err)
	if !resolved.HasLoaded(unitID) {
		t.Fatalf("%s did not load after selecting %s via own", unitID, packID)
	}
	if eff, ok := resolved.Loaded[unitID]; !ok || eff.WinnerPackID != packID {
		t.Fatalf("resolved winner for %s = %+v, want %s", unitID, eff, packID)
	}

	type rawOpSchema struct {
		Description   string   `yaml:"description"`
		PathArguments []string `yaml:"path_arguments"`
	}
	decodeSchema := func(path string) rawOpSchema {
		t.Helper()
		raw, readErr := os.ReadFile(path)
		testutil.FailErr(t, "read "+path, readErr)
		var doc rawOpSchema
		testutil.FailErr(t, "decode "+path, yaml.Unmarshal(raw, &doc))
		return doc
	}
	exampleSchema := decodeSchema(filepath.Join(examplePackDir(t, collisionExamplePack), "tools", "operation-schemas", "wc.yaml"))
	stockSchema := decodeSchema(filepath.Join(configlayout.FindModuleRoot(), "config", "packs", "painted-wolf", "platform", "tools", "operation-schemas", "wc.yaml"))
	if exampleSchema.Description == "" || exampleSchema.Description == stockSchema.Description {
		t.Fatalf("example wc schema description must be non-empty and differ from stock: example=%q stock=%q",
			exampleSchema.Description, stockSchema.Description)
	}

	regSchemas, err := extpacks.LoadEffectiveRegistrySchemas(resolved)
	testutil.FailErr(t, "LoadEffectiveRegistrySchemas", err)
	wcEntry, ok := regSchemas.Tools["wc"]
	if !ok {
		t.Fatal("resolved registry schemas missing wc operation schema")
	}
	if wcEntry.Description != exampleSchema.Description || wcEntry.Description == stockSchema.Description {
		t.Fatalf("resolved wc description = %q, want example override %q (not stock %q)",
			wcEntry.Description, exampleSchema.Description, stockSchema.Description)
	}
	if !slices.Equal(wcEntry.PathArguments, exampleSchema.PathArguments) {
		t.Fatalf("wc operation schema path_arguments = %v, want %v", wcEntry.PathArguments, exampleSchema.PathArguments)
	}

	toolSchemas, _, err := extpacks.LoadEffectiveToolSchemas(resolved)
	testutil.FailErr(t, "LoadEffectiveToolSchemas", err)
	if _, exists := toolSchemas.Tools["wc"]; exists {
		t.Fatal("wc is a command operation schema and must not appear in top-level LoadEffectiveToolSchemas")
	}
}
