package inject_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerroster"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// The turn state names a worker beside a tool exactly when the host would
// accept that tool for it, whatever other worker is listed.
func TestTurnStateNamesEachWorkerForItsAdmittedActions(t *testing.T) {
	renderer := prompts.NewInjectRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: testConfigRoot(t)}))
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	rows := rowsPerWorkerState()
	for _, mode := range api.AllSessionModeValues() {
		reader, err := prompts.NewReader(prompts.HostFacts{Profiles: profiles, RootCount: 1, SessionMode: string(mode)}, prompts.TurnProjection{
			ProfileID: prompts.CoordinatorProfileID, Declared: true,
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
				for tool, admits := range map[string]func(workerroster.Row) bool{
					"instruct_worker": func(row workerroster.Row) bool {
						return row.TakesInstruction && (mode != api.SessionModeAsk || row.ScopeMode == string(api.TaskScopeModeRead))
					},
					"preview_overlay": func(row workerroster.Row) bool { return slices.Contains(row.ResultOps, workerstate.OpPreview) },
					"promote_overlay": func(row workerroster.Row) bool { return slices.Contains(row.ResultOps, workerstate.OpPromote) },
					"reject_overlay":  func(row workerroster.Row) bool { return slices.Contains(row.ResultOps, workerstate.OpReject) },
					"shelve_overlay":  func(row workerroster.Row) bool { return slices.Contains(row.ResultOps, workerstate.OpShelve) },
				} {
					offered, _ := reader.Facts()["profile_has_"+tool].(bool)
					var lines strings.Builder
					for line := range strings.Lines(block) {
						if strings.Contains(line, "`"+tool+"`") {
							lines.WriteString(line)
						}
					}
					for _, row := range pair {
						admitted := offered && admits(row)
						if named := strings.Contains(lines.String(), "`"+row.Name+"`"); named != admitted {
							t.Errorf("%s: %s of %s beside %s: named = %t, admitted = %t:\n%s", mode, tool, row.Name, pairOther(pair, row), named, admitted, block)
						}
					}
				}
			}
		}
	}
}

func pairOther(pair []workerroster.Row, row workerroster.Row) string {
	if pair[0].Name == row.Name {
		return pair[1].Name
	}
	return pair[0].Name
}

// rowsPerWorkerState has a worker for each set of operations a result admits and
// for each state that decides about an instruction.
func rowsPerWorkerState() []workerroster.Row {
	settled := &workerstate.Round{Settled: true, Reported: true}
	var rows []workerroster.Row
	for _, state := range []struct {
		name     string
		facts    workerstate.Facts
		change   workerstate.ResultChange
		inFlight bool
	}{
		{"idle", workerstate.Facts{Latest: settled}, workerstate.ResultChangeNone, false},
		{"changes", workerstate.Facts{Latest: settled, OpenChanges: true}, workerstate.ResultChangeOpen, false},
		{"landing", workerstate.Facts{Latest: settled, OpenChanges: true}, workerstate.ResultChangeOpen, true},
		{"running", workerstate.Facts{Latest: &workerstate.Round{}}, workerstate.ResultChangeOpen, false},
		{"queued", workerstate.Facts{Latest: &workerstate.Round{Queued: true}}, workerstate.ResultChangeNone, false},
		{"parked", workerstate.Facts{Latest: &workerstate.Round{Parked: true}}, workerstate.ResultChangeNone, false},
		{"asking", workerstate.Facts{Latest: &workerstate.Round{DecisionPending: true}}, workerstate.ResultChangeNone, false},
		{"landed", workerstate.Facts{Latest: settled}, workerstate.ResultChangeLanded, false},
		{"findings", workerstate.Facts{Latest: settled, UnaccountedComplete: true}, workerstate.ResultChangeNone, false},
		{"failed", workerstate.Facts{Latest: &workerstate.Round{Settled: true}}, workerstate.ResultChangeNone, false},
		{"damaged", workerstate.Facts{Latest: settled, ResultUnreadable: true}, workerstate.ResultChangeNone, false},
		{"closed", workerstate.Facts{Latest: settled, Closed: true, ShelvedChanges: true}, workerstate.ResultChangeShelved, false},
	} {
		view := workerstate.Derive(state.facts)
		for _, scope := range api.AllTaskScopeModeValues() {
			name := state.name + "-" + string(scope)
			rows = append(rows, workerroster.Row{
				Name: name, ScopeMode: string(scope), State: view.State, Reason: view.Reason,
				TakesInstruction: view.Admits(workerstate.OpInstruct), ChildSessionID: "chat",
				Result: &workerroster.Result{Handle: "result-" + name},
				ResultOps: workerstate.DeriveResult(state.facts, workerstate.ResultFacts{
					Settled: true, Change: state.change, Reviewable: state.change != workerstate.ResultChangeNone, PromotionInFlight: state.inFlight,
				}),
			})
		}
	}
	return rows
}
