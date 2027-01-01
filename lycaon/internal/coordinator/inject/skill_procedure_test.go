package inject_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRenderSkillProcedureBlockGatesResourceInstructionOnResources(t *testing.T) {
	renderer := promptstest.InjectRenderer(t)
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	coordReader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		HasGit:    true,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		Declared:  true,
	})
	testutil.FailErr(t, "NewReader coordinator", err)

	resourceless, err := inject.RenderSkillProcedureBlock(t.Context(), renderer, coordReader, "s1", "coordinator", turnload.SkillPreload{
		Name: "prepare-a-release",
		Body: "Check the version file.",
	})
	testutil.FailErr(t, "render resourceless skill procedure", err)
	if !strings.Contains(resourceless, "### Procedure: prepare-a-release") || !strings.Contains(resourceless, "Check the version file.") {
		t.Fatalf("missing procedure header or body:\n%s", resourceless)
	}
	if strings.Contains(resourceless, "skills_read") {
		t.Fatalf("resourceless skill procedure advertised skills_read:\n%s", resourceless)
	}

	withResources, err := inject.RenderSkillProcedureBlock(t.Context(), renderer, coordReader, "s1", "coordinator", turnload.SkillPreload{
		Name:      "verify-a-change",
		Body:      "Run the checks.",
		Tool:      "command",
		Resources: []string{"references/failure-triage.md", "scripts/check.sh"},
	})
	testutil.FailErr(t, "render resource-bearing skill procedure", err)
	for _, want := range []string{
		"when `command` was first called",
		`skills_read({"need":"verify-a-change","resource":"relative/path"})`,
		"references/failure-triage.md, scripts/check.sh",
	} {
		if !strings.Contains(withResources, want) {
			t.Fatalf("resource-bearing procedure missing %q:\n%s", want, withResources)
		}
	}
}
