package assembly

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/readerfacts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

// The pinned controls include the shared folder wording for each surface.
// To inspect their digests after changing prompt copy, run:
//
//	./task test:digest -- ./internal/coordinator/assembly -run '^TestPythonClosedPromptControls$' -v -count=1
func TestPythonClosedPromptControls(t *testing.T) {
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load control profiles", err)
	for _, row := range []struct {
		name, agent, profile, project string
		mode                          api.SessionMode
		digest                        string
	}{
		{"coordinator_stock", "coordinator", "coordinator", "", api.SessionModeAgent, "2891ac4e2c02142aa2ca7a22c1b81a247b3386d0f87b11929ffdc93ba4b2aeed"},
		{"coordinator_project", "coordinator", "coordinator", "project", api.SessionModeAgent, "2891ac4e2c02142aa2ca7a22c1b81a247b3386d0f87b11929ffdc93ba4b2aeed"},
		{"coordinator_python", "coordinator", "coordinator", "", api.SessionModeAgent, "1095e35dfaa21be00b790c856eacb439db19269f20a0e7ca67b2214bc0fd2646"},
		{"implementer_project", "implementer", "implement", "project", api.SessionModeAgent, "b968add83cba3af111b76b67d6776803206ddd897649d3c254ed45bd3d4d91c5"},
		{"implementer_ask", "implementer", "implement", "project", api.SessionModeAsk, "b968add83cba3af111b76b67d6776803206ddd897649d3c254ed45bd3d4d91c5"},
	} {
		t.Run(row.name, func(t *testing.T) {
			session := &api.Session{ID: "render-control", ProjectID: row.project, Mode: row.mode, AgentType: row.agent, Posture: api.SessionPostureBuild}
			if row.agent == "implementer" {
				session.ParentSessionID = "parent"
			}
			host, err := readerfacts.Derive(readerfacts.Observation{Session: session, Profiles: profiles, Roots: []projectroot.RootRef{{ID: "primary"}}, IsRepo: func(string) bool { return false }})
			testutil.FailErr(t, "derive session facts", err)
			names := []string{"python"}
			turn := prompts.TurnProjection{ProfileID: row.profile, Offered: names, Plan: toolsurface.Compile(names, nil)}
			if row.agent == "coordinator" {
				turn.SurfaceID = "implement_investigate"
				if row.name == "coordinator_stock" || row.name == "coordinator_project" {
					turn.Plan, err = prompts.CompileSurfacePlan(turn.SurfaceID, 1)
					testutil.FailErr(t, "compile coordinator projection", err)
					turn.Offered = turn.Plan.ImmediateNames()
				}
			}
			reader, err := prompts.NewReader(host, turn)
			testutil.FailErr(t, "build request reader", err)
			if !slices.Contains(reader.Offered(), "python") {
				t.Fatal("control did not offer Python")
			}
			if resolves, _ := reader.Facts()["python_resolves_secrets"].(bool); resolves {
				t.Fatal("control advertised managed requests")
			}
			pe := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
			var body string
			if row.agent == "coordinator" {
				engine := &AssemblyEngine{}
				engine.SetDeps(AssemblyDeps{Prompts: pe, Selection: &selectionFixture{}, TurnReader: func(context.Context, *api.Session, []api.Message, inject.CoordinatorTurnFrame) (prompts.Reader, error) {
					return reader, nil
				}})
				frame := inject.CoordinatorTurnFrame{RunContext: api.CoordinatorRunContext{PhaseCoordinatorSurface: turn.SurfaceID}}
				body, err = testPromptSurface(engine).renderCoordinatorStablePrompt(t.Context(), pe, "", session, frame, nil, nil, map[string]any{"project_dir": "/workspace"})
			} else {
				body, err = prompts.RenderPersona(t.Context(), pe, row.agent, reader, nil)
			}
			testutil.FailErr(t, "assemble control prompt", err)
			sum := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
			t.Logf("assembled prompt bytes=%d sha256=%s", len(body), sum)
			if sum != row.digest {
				t.Errorf("assembled prompt digest differs from pinned control: got %s, want %s", sum, row.digest)
			}
		})
	}
}
