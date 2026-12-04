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

// To regenerate the main digests, copy this file into the same package at
// 3e69996c8951f79cd5f3a9cfa4da55e2feccd905 and run from the repository root:
//
//	./task test:digest -- ./internal/coordinator/assembly \
//	  -run '^TestPythonClosedPromptControls$/(coordinator_python|implementer_.*)$' -v -count=1
//
// The stock coordinator also renders the managed-secret tool guidance from the
// companion milestone. Regenerate its digest at the integrated companion base ef2006e895 with
// the same command with coordinator_stock or coordinator_project. Each row
// reports the SHA-256 and byte count of the complete assembled prompt.
func TestPythonClosedPromptControls(t *testing.T) {
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load control profiles", err)
	for _, row := range []struct {
		name, agent, profile, project string
		mode                          api.SessionMode
		digest                        string
	}{
		{"coordinator_stock", "coordinator", "coordinator", "", api.SessionModeAgent, "b3ebc8ff25025df09718821dcfac67664213951a2fe40105ac18a969c0dc5516"},
		{"coordinator_project", "coordinator", "coordinator", "project", api.SessionModeAgent, "b3ebc8ff25025df09718821dcfac67664213951a2fe40105ac18a969c0dc5516"},
		{"coordinator_python", "coordinator", "coordinator", "", api.SessionModeAgent, "097fd8feb4b208779fcd2b7b2f4c15bb0893ce0ffdf22893973825eb203dfbed"},
		{"implementer_project", "implementer", "implement", "project", api.SessionModeAgent, "eec1f66096dafc7211936e4870323df631811860d9e5748eaaf5b521c6d3c6d9"},
		{"implementer_ask", "implementer", "implement", "project", api.SessionModeAsk, "eec1f66096dafc7211936e4870323df631811860d9e5748eaaf5b521c6d3c6d9"},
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
