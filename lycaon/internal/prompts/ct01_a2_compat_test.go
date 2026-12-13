package prompts_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

// A2: A project prompt override referencing removed reader facts
// (profile_has_summarize / profile_has_survey_repo) alongside a legacy
// .paintedwolf/survey/*.yaml overlay loads and renders cleanly without error.
func TestCT01ProjectOverrideWithRemovedOrientationVarsAndLegacySurveyOverlay(t *testing.T) {
	projectRoot := t.TempDir()
	overlayDir := filepath.Join(projectRoot, ".paintedwolf")
	promptDir := prompts.ProjectPromptFilesDir(overlayDir)
	surveyDir := filepath.Join(overlayDir, "survey")

	testutil.FailErr(t, "mkdir prompts", os.MkdirAll(filepath.Join(promptDir, "guidance"), 0o755))
	testutil.FailErr(t, "mkdir legacy survey overlay", os.MkdirAll(surveyDir, 0o755))
	testutil.FailErr(t, "write legacy survey yaml", os.WriteFile(
		filepath.Join(surveyDir, "custom_bundle.yaml"),
		[]byte("id: custom_bundle\ndescription: legacy survey overlay\n"),
		0o600,
	))
	testutil.FailErr(t, "write override template", os.WriteFile(
		filepath.Join(promptDir, "guidance", "ct01-project-override.md"),
		[]byte("header{% if profile_has_summarize %} SUM{% endif %}{% if profile_has_survey_repo %} SURV{% endif %} footer"),
		0o600,
	))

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

	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{
		ModuleRoot:    configlayout.FindModuleRoot(),
		ProjectActive: promptDir,
	})
	rendered, err := engine.Render(context.Background(), "guidance/ct01-project-override.md", vars)
	testutil.FailErr(t, "render project override with legacy survey overlay", err)
	if strings.TrimSpace(rendered) != "header footer" {
		t.Fatalf("rendered override = %q, want %q", rendered, "header footer")
	}
}
