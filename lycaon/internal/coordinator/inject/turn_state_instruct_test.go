package inject_test

import (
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

// The turn state names a worker beside the instruction tool exactly when the
// host would accept an instruction to it, whatever other workers are listed.
func TestTurnStateOffersOnlyAdmittedInstructions(t *testing.T) {
	renderer := prompts.NewInjectRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: testConfigRoot(t)}))
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	plans, err := surface.CompileToolPlans(1)
	testutil.FailErr(t, "CompileToolPlans", err)
	rows := rowsBetweenRounds()
	for _, mode := range api.AllSessionModeValues() {
		plan := plans["implement_investigate"]
		reader, err := prompts.NewReader(prompts.HostFacts{Profiles: profiles, RootCount: 1, SessionMode: string(mode)}, prompts.TurnProjection{
			ProfileID: prompts.CoordinatorProfileID, SurfaceID: "implement_investigate", Plan: plan, Offered: plan.AddressableNames(),
		})
		testutil.FailErr(t, "NewReader", err)
		for _, first := range rows {
			for _, second := range rows {
				if first.Name == second.Name {
					continue
				}
				pair := []workerroster.Row{first, second}
				block, err := inject.RenderTurnStateBlock(t.Context(), renderer, "sess", inject.TurnStateInjectInput{
					Reader: reader, Workers: workerroster.Roster{Rows: pair}.Vars(),
				})
				testutil.FailErr(t, "RenderTurnStateBlock", err)
				var offers strings.Builder
				for line := range strings.Lines(block) {
					if strings.Contains(line, "`instruct_worker`") {
						offers.WriteString(line)
					}
				}
				for _, row := range pair {
					admitted := row.TakesInstruction && (mode != api.SessionModeAsk || row.ScopeMode == string(api.TaskScopeModeRead))
					if named := strings.Contains(offers.String(), "`"+row.Name+"`"); named != admitted {
						t.Errorf("%s: %s beside %s and %s: named = %t, admitted = %t:\n%s", mode, row.Name, first.Name, second.Name, named, admitted, block)
					}
				}
			}
		}
	}
}

func rowsBetweenRounds() []workerroster.Row {
	settled := &workerstate.Round{Settled: true, Reported: true}
	var rows []workerroster.Row
	for _, state := range []struct {
		name   string
		facts  workerstate.Facts
		change workerstate.ResultChange
	}{
		{"idle", workerstate.Facts{Latest: settled}, workerstate.ResultChangeNone},
		{"changes", workerstate.Facts{Latest: settled, OpenChanges: true}, workerstate.ResultChangeOpen},
		{"findings", workerstate.Facts{Latest: settled, UnaccountedComplete: true}, workerstate.ResultChangeNone},
		{"failed", workerstate.Facts{Latest: &workerstate.Round{Settled: true}}, workerstate.ResultChangeNone},
		{"damaged", workerstate.Facts{Latest: settled, ResultUnreadable: true}, workerstate.ResultChangeNone},
		{"closed", workerstate.Facts{Latest: settled, Closed: true, ShelvedChanges: true}, workerstate.ResultChangeShelved},
	} {
		view := workerstate.Derive(state.facts)
		for _, scope := range api.AllTaskScopeModeValues() {
			name := state.name + "-" + string(scope)
			rows = append(rows, workerroster.Row{
				Name: name, ScopeMode: string(scope), State: view.State, Reason: view.Reason,
				TakesInstruction: view.Admits(workerstate.OpInstruct), ChildSessionID: "chat",
				Result: &workerroster.Result{Handle: "result-" + name},
				ResultOps: workerstate.DeriveResult(state.facts, workerstate.ResultFacts{
					Settled: true, Change: state.change, Reviewable: state.change != workerstate.ResultChangeNone,
				}),
			})
		}
	}
	return rows
}
