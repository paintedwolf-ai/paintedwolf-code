package inject_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
)

// TestValidationExecutionStandingPromptOmitsRowVerify verifies that the
// standing validation-execution partial never teaches `verify pN` or
// `| verify pN` unconditionally to either coordinator or worker.
func TestValidationExecutionStandingPromptOmitsRowVerify(t *testing.T) {
	root := testConfigRoot(t)
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root})
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	plans, err := surface.CompileToolPlans(1)
	testutil.FailErr(t, "CompileToolPlans", err)

	coordReader, err := prompts.NewReader(promptstest.WithRecords(prompts.HostFacts{
		Profiles:    profiles,
		RootCount:   1,
		WebSearch:   true,
		SessionMode: "agent",
	}), prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: "implement_investigate",
		Plan:      plans["implement_investigate"],
		Offered:   plans["implement_investigate"].ImmediateNames(),
	})
	testutil.FailErr(t, "coordinator reader", err)

	workerReader, err := prompts.NewReader(promptstest.WithRecords(prompts.HostFacts{
		Profiles:    profiles,
		RootCount:   1,
		SessionMode: "agent",
	}), prompts.TurnProjection{
		ProfileID: "implement",
		Offered:   readerDeclaredOffer(profiles, "implement", []string{"command"}, map[string]bool{"command": true}),
		Declared:  true,
	})
	testutil.FailErr(t, "worker reader", err)

	for _, actor := range []struct {
		name   string
		reader prompts.Reader
	}{
		{name: "coordinator", reader: coordReader},
		{name: "worker", reader: workerReader},
	} {
		t.Run(actor.name, func(t *testing.T) {
			vars := actor.reader.Merge(map[string]any{"verify_command": "go test ./..."})
			out, err := engine.Render("partials/validation-execution.md", vars)
			testutil.FailErr(t, "render validation-execution.md", err)
			if !strings.Contains(out, "| verify") {
				t.Fatalf("expected `| verify` in standing prompt, got:\n%s", out)
			}
			if strings.Contains(out, "verify pN") || strings.Contains(out, "| verify pN") {
				t.Fatalf("standing prompt must not teach `verify pN` unconditionally, got:\n%s", out)
			}
		})
	}
}
