package prompts_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/projectcontrib"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

// A2: Exercise the production project configuration scanner and prompt overlay
// loader when a project contains both a legacy .paintedwolf/survey/*.yaml
// overlay and a project prompt override referencing removed reader facts
// (profile_has_summarize, profile_has_survey_repo).
func TestCT01ProjectOverrideWithRemovedOrientationVarsAndLegacySurveyOverlay(t *testing.T) {
	projectRoot := t.TempDir()
	overlayDir := filepath.Join(projectRoot, settingsoverlay.DirName())
	promptDir := prompts.ProjectPromptFilesDir(projectRoot)
	surveyDir := filepath.Join(overlayDir, "survey")

	testutil.FailErr(t, "mkdir prompts", os.MkdirAll(filepath.Join(promptDir, "guidance"), 0o755))
	testutil.FailErr(t, "mkdir legacy survey overlay", os.MkdirAll(surveyDir, 0o755))
	testutil.FailErr(t, "write legacy survey yaml", os.WriteFile(
		filepath.Join(surveyDir, "custom_bundle.yaml"),
		[]byte("id: custom_bundle\ndescription: legacy survey overlay\n"),
		0o600,
	))
	const (
		summarizeBranchSentinel = "CT01_REMOVED_SUMMARIZE_BRANCH"
		surveyBranchSentinel    = "CT01_REMOVED_SURVEY_BRANCH"
		overrideAppliedSentinel = "CT01_OVERRIDE_APPLIED"
	)
	testutil.FailErr(t, "write override template", os.WriteFile(
		filepath.Join(promptDir, "guidance", "tool-procedures.md"),
		[]byte(overrideAppliedSentinel+"{% if profile_has_summarize %} "+summarizeBranchSentinel+"{% endif %}{% if profile_has_survey_repo %} "+surveyBranchSentinel+"{% endif %}\n"),
		0o600,
	))

	// 1. Production project contribution scanner sees the prompt override and
	// ignores the legacy .paintedwolf/survey/ directory without error.
	inv := projectcontrib.NewInventory()
	defer inv.Close()
	manifest, err := inv.Scan(t.Context(), []string{projectRoot})
	testutil.FailErr(t, "scan project contributions", err)

	overrideSurface, ok := manifest.Surface(projectcontrib.SurfacePromptOverrides)
	if !ok || overrideSurface.Count != 1 {
		t.Fatalf("prompt_overrides surface = %+v (ok=%v), want 1 override", overrideSurface, ok)
	}
	if settingsSurface, ok := manifest.Surface(projectcontrib.SurfaceProjectSettings); ok {
		for _, item := range settingsSurface.Items {
			if strings.Contains(item.Name, "survey") {
				t.Fatalf("legacy survey overlay leaked into project_settings: %+v", settingsSurface.Items)
			}
		}
	}

	// 2. Production prompt reader omits both removed orientation reader facts.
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
	for _, removed := range []string{"profile_has_summarize", "profile_has_survey_repo"} {
		if _, present := vars[removed]; present {
			t.Fatalf("removed reader fact %q still emitted in Vars", removed)
		}
	}

	// 3. Production WithProjectOverlay layers the project override over bundled
	// guidance, advances the snapshot revision, renders without error, and
	// evaluates both removed fact guards as false.
	baseEngine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{
		ModuleRoot: configlayout.FindModuleRoot(),
	})
	overlayEngine := baseEngine.WithProjectOverlay(projectRoot)
	baseSnap, err := baseEngine.Snapshot()
	testutil.FailErr(t, "base snapshot", err)
	overlaySnap, err := overlayEngine.Snapshot()
	testutil.FailErr(t, "overlay snapshot", err)
	if baseSnap.Revision() == overlaySnap.Revision() {
		t.Fatal("WithProjectOverlay did not advance prompt revision")
	}

	rendered, err := overlayEngine.Render(context.Background(), "guidance/tool-procedures.md", vars)
	testutil.FailErr(t, "render project override with legacy survey overlay", err)
	if !strings.Contains(rendered, overrideAppliedSentinel) {
		t.Fatalf("project override did not render through WithProjectOverlay: %q", rendered)
	}
	if strings.Contains(rendered, summarizeBranchSentinel) || strings.Contains(rendered, surveyBranchSentinel) {
		t.Fatalf("removed orientation branch evaluated true in rendered override: %q", rendered)
	}
}
