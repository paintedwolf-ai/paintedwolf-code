package prompts_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/projectcontrib"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/releasecontract/releasecontracttest"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

// A project override outlives the tools it was written for. One that asks for
// a retired tool still renders, and its passage about that tool stays out.
func TestProjectOverrideAskingForRetiredToolsRendersWithoutThem(t *testing.T) {
	moduleRoot := configlayout.FindModuleRoot()
	catalog, err := os.ReadFile(filepath.Join(filepath.Dir(moduleRoot), "schemas", "agent-public-retirements.json"))
	testutil.FailErr(t, "read retirement record", err)
	retired, err := releasecontracttest.RetiredToolNames(catalog)
	testutil.FailErr(t, "decode retirement record", err)
	if len(retired) == 0 {
		t.Fatal("the retirement record names no tool")
	}
	body := "OVERRIDE_APPLIED"
	for _, name := range retired {
		body += fmt.Sprintf("{%% if profile_has_%s %%} BRANCH:%s;{%% endif %%}", name, name)
	}
	projectRoot := t.TempDir()
	guidanceDir := filepath.Join(prompts.ProjectPromptFilesDir(projectRoot), "guidance")
	testutil.FailErr(t, "mkdir prompts", os.MkdirAll(guidanceDir, 0o755))
	testutil.FailErr(t, "write override", os.WriteFile(filepath.Join(guidanceDir, "tool-procedures.md"), []byte(body+"\n"), 0o600))

	offered := []string{"command", "recall", "task"}
	toolMap := map[string]bool{}
	for _, name := range offered {
		toolMap[name] = true
	}
	reader, err := prompts.NewReader(prompts.HostFacts{
		Profiles: []sandbox.ToolProfile{{
			ID:             prompts.CoordinatorProfileID,
			Tools:          toolMap,
			CommandEffects: toolcontract.AllCommandEffects(),
		}},
		RootCount: 1,
		HasGit:    true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		Plan:      toolsurface.Compile(offered, nil),
		Offered:   offered,
	})
	testutil.FailErr(t, "new reader", err)
	vars, err := prompts.Vars(reader, nil)
	testutil.FailErr(t, "reader vars", err)

	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: moduleRoot}).WithProjectOverlay(projectRoot)
	rendered, err := engine.Render(t.Context(), "guidance/tool-procedures.md", vars)
	testutil.FailErr(t, "render project override", err)
	if !strings.Contains(rendered, "OVERRIDE_APPLIED") {
		t.Fatalf("project override did not render: %q", rendered)
	}
	if strings.Contains(rendered, "BRANCH:") {
		t.Fatalf("a retired tool counts as available: %q", rendered)
	}
}

// Project bundles of the retired repository survey stay in projects. The
// scanner neither fails on them nor lists them as project settings.
func TestProjectScanIgnoresBundlesOfTheRetiredSurvey(t *testing.T) {
	projectRoot := t.TempDir()
	surveyDir := filepath.Join(projectRoot, settingsoverlay.DirName(), "survey")
	testutil.FailErr(t, "mkdir survey", os.MkdirAll(surveyDir, 0o755))
	testutil.FailErr(t, "write survey bundle", os.WriteFile(
		filepath.Join(surveyDir, "custom_bundle.yaml"), []byte("id: custom_bundle\n"), 0o600))

	inv := projectcontrib.NewInventory()
	defer inv.Close()
	manifest, err := inv.Scan(t.Context(), []string{projectRoot})
	testutil.FailErr(t, "scan project contributions", err)
	if surface, ok := manifest.Surface(projectcontrib.SurfaceProjectSettings); ok {
		for _, item := range surface.Items {
			if strings.Contains(item.Name, "survey") {
				t.Fatalf("survey bundle listed as project setting: %+v", surface.Items)
			}
		}
	}
}
