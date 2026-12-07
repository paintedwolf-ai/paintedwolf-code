package prompts_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestBR09TransitionVariablesAndReadOnlyCommandFacts(t *testing.T) {
	// 1. Transition variables: product_writes_allowed is true only on implement_investigate.
	for _, tc := range []struct {
		surface string
		wantPWA bool
		dwr     bool
		sib     int
	}{
		{"implement_investigate", true, true, 0},
		{"implement_synthesis", false, false, 0},
		{"implement_dispatch", false, false, 0},
		{"implement_park", false, true, 2},
		{"implement_overlay_review", false, true, 1},
		{"implement_overlay_promote", false, true, 0},
		{"observe_investigate", false, false, 0},
	} {
		into := map[string]any{}
		err := prompts.MergeCoordinatorPromptVars(tc.surface, prompts.ExecutionModePromptTransition{
			ExecutionModePrevious: "orchestrate",
			ExecutionModeEntered:  "investigate",
			ExecutionModeLeft:     "orchestrate",
			DirectWorkReturns:     tc.dwr,
			SiblingsInFlight:      tc.sib,
		}, "", into)
		testutil.FailErr(t, "MergeCoordinatorPromptVars "+tc.surface, err)
		if into["product_writes_allowed"] != tc.wantPWA {
			t.Fatalf("%s: product_writes_allowed = %v, want %v", tc.surface, into["product_writes_allowed"], tc.wantPWA)
		}
		if into["direct_work_returns"] != tc.dwr {
			t.Fatalf("%s: direct_work_returns = %v, want %v", tc.surface, into["direct_work_returns"], tc.dwr)
		}
		if into["siblings_in_flight"] != tc.sib {
			t.Fatalf("%s: siblings_in_flight = %v, want %d", tc.surface, into["siblings_in_flight"], tc.sib)
		}
	}

	// 2. Step 1 invariant: park, dispatch, and review have command on the floor with
	//    profile_command_mutation=false and profile_command_external_exec=false.
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	for _, surf := range []string{"implement_park", "implement_dispatch", "implement_overlay_review"} {
		plan, err := prompts.CompileSurfacePlan(surf, 1)
		testutil.FailErr(t, "CompileSurfacePlan "+surf, err)
		reader, err := prompts.NewReader(prompts.HostFacts{
			SessionMode:    "agent",
			Profiles:       profiles,
			RootCount:      1,
			HasGit:         true,
			HasAnyGitRoot:  true,
			WebSearch:      true,
			SpawnAllowlist: spawn.AmbientAllowedAgents(),
		}, prompts.TurnProjection{
			ProfileID: prompts.CoordinatorProfileID,
			SurfaceID: surf,
			Plan:      plan,
			Offered:   plan.ImmediateNames(),
		})
		testutil.FailErr(t, "NewReader "+surf, err)
		facts := reader.Facts()
		if facts["profile_has_command"] != true {
			t.Fatalf("%s: profile_has_command = %v, want true", surf, facts["profile_has_command"])
		}
		if facts["profile_command_mutation"] != false {
			t.Fatalf("%s: profile_command_mutation = %v, want false", surf, facts["profile_command_mutation"])
		}
		if facts["profile_command_external_exec"] != false {
			t.Fatalf("%s: profile_command_external_exec = %v, want false", surf, facts["profile_command_external_exec"])
		}
		if facts["execution_mode"] != "orchestrate" {
			t.Fatalf("%s: execution_mode = %v, want orchestrate", surf, facts["execution_mode"])
		}
	}
}
