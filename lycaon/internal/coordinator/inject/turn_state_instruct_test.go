package inject_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerroster"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// The turn state offers an instruction to a worker between rounds only when
// the host would accept it.
func TestTurnStateOffersOnlyAdmittedInstructions(t *testing.T) {
	renderer := prompts.NewInjectRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: testConfigRoot(t)}))
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	plans, err := surface.CompileToolPlans(1)
	testutil.FailErr(t, "CompileToolPlans", err)
	settled := &workerstate.Round{Settled: true, Reported: true}
	for _, mode := range api.AllSessionModeValues() {
		plan := plans["implement_investigate"]
		reader, err := prompts.NewReader(prompts.HostFacts{Profiles: profiles, RootCount: 1, SessionMode: string(mode)}, prompts.TurnProjection{
			ProfileID: prompts.CoordinatorProfileID, SurfaceID: "implement_investigate", Plan: plan, Offered: plan.AddressableNames(),
		})
		testutil.FailErr(t, "NewReader", err)
		for name, facts := range map[string]workerstate.Facts{
			"idle":       {Latest: settled},
			"delivered":  {Latest: settled, OpenChanges: true},
			"accounting": {Latest: settled, UnaccountedComplete: true},
			"failed":     {Latest: &workerstate.Round{Settled: true}},
			"damaged":    {Latest: settled, ResultUnreadable: true},
			"closed":     {Latest: settled, Closed: true},
		} {
			for _, scope := range api.AllTaskScopeModeValues() {
				t.Run(fmt.Sprintf("%s/%s/%s", mode, name, scope), func(t *testing.T) {
					view := workerstate.Derive(facts)
					block, err := inject.RenderTurnStateBlock(t.Context(), renderer, "sess", inject.TurnStateInjectInput{
						Reader: reader,
						Workers: workerroster.Roster{Rows: []workerroster.Row{{
							Name: "parser-fix", ScopeMode: string(scope), State: view.State, Reason: view.Reason,
							TakesInstruction: view.Admits(workerstate.OpInstruct), ChildSessionID: "chat",
						}}}.Vars(),
					})
					testutil.FailErr(t, "RenderTurnStateBlock", err)
					admitted := view.Admits(workerstate.OpInstruct) && (mode != api.SessionModeAsk || scope == api.TaskScopeModeRead)
					if offered := strings.Contains(block, "`instruct_worker`"); offered != admitted {
						t.Fatalf("instruction offered = %t, admitted = %t:\n%s", offered, admitted, block)
					}
				})
			}
		}
	}
}
