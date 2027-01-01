package promptrender

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil/enumvalues"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerroster"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

type p9OpCase struct {
	state api.WorkerState
	ops   []workerstate.Operation
}

// p9TurnStateMatrixInputs generates TurnStateInjectInput cells for the full
// Cartesian product of unique operation sets returned by workerstate.DeriveResult
// and earlier unresolved result counts (none, one, many), and every two workers
// whose results admit different operations.
func p9TurnStateMatrixInputs(reader prompts.Reader) []inject.TurnStateInjectInput {
	seen := map[string]bool{}
	var opCases []p9OpCase
	workerVariants := []struct {
		facts workerstate.Facts
		state api.WorkerState
	}{
		{workerstate.Facts{Latest: &workerstate.Round{Settled: true, Reported: true}}, api.WorkerStateDelivered},
		{workerstate.Facts{Latest: &workerstate.Round{}}, api.WorkerStateWorking},
		{workerstate.Facts{Latest: &workerstate.Round{DecisionPending: true}}, api.WorkerStateAsking},
	}
	for _, wv := range workerVariants {
		for _, change := range workerstate.AllResultChangeValues() {
			for _, accounted := range []bool{false, true} {
				for _, inFlight := range []bool{false, true} {
					ops := workerstate.DeriveResult(wv.facts, workerstate.ResultFacts{
						Settled:           true,
						Change:            change,
						Reviewable:        change != workerstate.ResultChangeNone,
						Accounted:         accounted,
						PromotionInFlight: inFlight,
					})
					key := string(wv.state) + ":" + joinOps(ops)
					if seen[key] {
						continue
					}
					seen[key] = true
					opCases = append(opCases, p9OpCase{state: wv.state, ops: ops})
				}
			}
		}
	}
	counts := []int{0, 1, 3}
	out := make([]inject.TurnStateInjectInput, 0, len(opCases)*len(counts))
	for _, oc := range opCases {
		for _, count := range counts {
			row := workerroster.Row{
				Name:                   "w-p9",
				Agent:                  "implementer",
				ScopeMode:              "write",
				State:                  oc.state,
				About:                  "Deliver staged edits",
				Result:                 &workerroster.Result{Handle: "res-p9", Disposition: "open"},
				ResultOps:              oc.ops,
				EarlierUnresolvedCount: count,
			}
			out = append(out, inject.TurnStateInjectInput{
				Reader:  reader,
				Workers: workerroster.Roster{Rows: []workerroster.Row{row}}.Vars(),
			})
		}
	}
	rowFor := func(name string, oc p9OpCase) workerroster.Row {
		return workerroster.Row{
			Name: name, Agent: "implementer", ScopeMode: "write", State: oc.state,
			Result: &workerroster.Result{Handle: "res-" + name, Disposition: "open"}, ResultOps: oc.ops,
		}
	}
	for i, first := range opCases {
		for _, second := range opCases[i+1:] {
			out = append(out, inject.TurnStateInjectInput{
				Reader:  reader,
				Workers: workerroster.Roster{Rows: []workerroster.Row{rowFor("parser-fix", first), rowFor("lexer-fix", second)}}.Vars(),
			})
		}
	}
	return out
}

func joinOps(ops []workerstate.Operation) string {
	parts := make([]string, len(ops))
	for i, op := range ops {
		parts[i] = string(op)
	}
	return strings.Join(parts, ",")
}

// runP35ResultChangesNotAdmittedMatrix sweeps RESULT_CHANGES_NOT_ADMITTED across
// each refused operation, each ResultChange value, later_round_unsettled, and
// promotion_in_flight (ledger P35).
func runP35ResultChangesNotAdmittedMatrix(
	ctx context.Context,
	harness *oarproducers.Harness,
	cells []oarproducers.AuthCell,
	checkRefusal func(label string, cell oarproducers.AuthCell, obs oarproducers.DeliveredRefusalObservation, data map[string]any),
) {
	workerCases := []struct {
		facts          workerstate.Facts
		laterUnsettled bool
	}{
		{workerstate.Facts{Latest: &workerstate.Round{}}, true},
		{workerstate.Facts{Latest: &workerstate.Round{DecisionPending: true}}, true},
		{workerstate.Facts{Latest: &workerstate.Round{Settled: true, Reported: true}}, false},
		{workerstate.Facts{Closed: true, Latest: &workerstate.Round{Settled: true, Reported: true}}, false},
	}
	opTools := []struct {
		op   workerstate.Operation
		tool string
	}{
		{workerstate.OpPreview, "preview_overlay"},
		{workerstate.OpPromote, "promote_overlay"},
		{workerstate.OpReject, "reject_overlay"},
		{workerstate.OpShelve, "shelve_overlay"},
	}
	for _, cell := range cells {
		for _, wc := range workerCases {
			view := workerstate.Derive(wc.facts)
			for _, change := range workerstate.AllResultChangeValues() {
				for _, inFlight := range []bool{false, true} {
					if inFlight && change != workerstate.ResultChangeOpen && change != workerstate.ResultChangeShelved {
						continue
					}
					rf := workerstate.ResultFacts{
						Settled:             true,
						Change:              change,
						Reviewable:          change != workerstate.ResultChangeNone,
						LaterRoundUnsettled: wc.laterUnsettled,
						PromotionInFlight:   inFlight,
					}
					admitted := workerstate.DeriveResult(wc.facts, rf)
					for _, ot := range opTools {
						if slices.Contains(admitted, ot.op) {
							continue
						}
						ref := &workerops.Refusal{
							Worker:        "parser-fix",
							Op:            ot.op,
							View:          view,
							ChangedResult: "result-p35",
							ResultScoped:  true,
							ResultOps:     admitted,
							ResultFacts:   rf,
						}
						var reject *toolrejection.ToolReject
						if !errors.As(worker.ToolRejectFromError(ot.tool, "parser-fix", "", ref, "result-p35"), &reject) {
							continue
						}
						obs := harness.ObserveRejectedTool(ctx, cell, ot.tool, map[string]any{"overlay_id": "result-p35"}, reject)
						lbl := fmt.Sprintf("oar/RESULT_CHANGES_NOT_ADMITTED:%s:%s:unsettled=%t:inflight=%t:%s (%s)", view.State, change, wc.laterUnsettled, inFlight, ot.op, cell.Label)
						checkRefusal(lbl, cell, obs, reject.Data)
					}
				}
			}
		}
	}
}

// workerStateRows shows one worker in every state and for every reason
// that the host derives, over the folder states, result statuses and
// dispositions that the roster prints. A value that no facts here lead to is an
// error, so a new one gets a cell.
func workerStateRows() ([]map[string]any, error) {
	open := func(r workerstate.Round) workerstate.Facts { return workerstate.Facts{Latest: &r} }
	settled := &workerstate.Round{Settled: true, Reported: true}
	reached := map[string]bool{}
	var rows []workerroster.Row
	folders, statuses := api.AllWorkerRosterWorkspaceStateValues(), api.AllWorkerSummaryStatusValues()
	for i, facts := range []workerstate.Facts{
		{Planned: true},
		open(workerstate.Round{Held: true}),
		open(workerstate.Round{RunPaused: true}),
		open(workerstate.Round{DecisionPending: true}),
		open(workerstate.Round{ApprovalWait: true}),
		open(workerstate.Round{Parked: true}),
		open(workerstate.Round{Queued: true}),
		open(workerstate.Round{}),
		open(workerstate.Round{Settled: true}),
		{Latest: settled, UnaccountedComplete: true},
		{Latest: settled, OpenChanges: true},
		{Latest: settled},
		{Recovery: workerstate.RecoveryNeeded},
		{InstructionsUnreadable: true},
		{Latest: settled, LatestUnreadable: true},
		{Latest: &workerstate.Round{}, LatestUnreadable: true},
		{Latest: settled, ResultUnreadable: true},
		{Closed: true, ShelvedChanges: true},
		{SessionUnusable: true, OpenChanges: true},
	} {
		view := workerstate.Derive(facts)
		reached[string(view.State)], reached[string(view.Reason)] = true, true
		rows = append(rows, workerroster.Row{
			Name: fmt.Sprintf("w-%d", i), Agent: "implementer", ScopeMode: "write",
			State: view.State, Reason: view.Reason, WorkspaceState: folders[i%len(folders)],
			TakesInstruction: view.Admits(workerstate.OpInstruct), ChildSessionID: "chat",
		})
	}
	dispositions, err := enumvalues.Of[api.WorkerResultDisposition]()
	if err != nil {
		return nil, err
	}
	for i := range max(len(dispositions), len(statuses)) {
		rows = append(rows, workerroster.Row{
			Name: fmt.Sprintf("w-result-%d", i), Agent: "implementer", ScopeMode: "write", State: api.WorkerStateIdle,
			Result: &workerroster.Result{
				Handle: fmt.Sprintf("res-%d", i), Status: string(statuses[i%len(statuses)]), Disposition: string(dispositions[i%len(dispositions)]),
			},
		})
	}
	reasons, err := enumvalues.Of[workerstate.Reason]()
	if err != nil {
		return nil, err
	}
	declared := make([]string, 0, len(reasons))
	for _, reason := range reasons {
		declared = append(declared, string(reason))
	}
	for _, state := range api.AllWorkerStateValues() {
		declared = append(declared, string(state))
	}
	for _, value := range declared {
		if !reached[value] {
			return nil, fmt.Errorf("no cell shows a worker with the state or reason %q", value)
		}
	}
	return workerroster.Roster{Rows: rows}.Vars(), nil
}

// instructableRosterInputs crosses every state that decides whether a worker
// takes an instruction between rounds with its scope and its conversation,
// alone and beside each other worker.
func instructableRosterInputs(reader prompts.Reader) []inject.TurnStateInjectInput {
	settled := &workerstate.Round{Settled: true, Reported: true}
	var rows []workerroster.Row
	for _, state := range []struct {
		facts  workerstate.Facts
		change workerstate.ResultChange
	}{
		{workerstate.Facts{Latest: settled}, workerstate.ResultChangeNone},
		{workerstate.Facts{Latest: settled, ShelvedChanges: true}, workerstate.ResultChangeShelved},
		{workerstate.Facts{Latest: settled, OpenChanges: true}, workerstate.ResultChangeOpen},
		{workerstate.Facts{Latest: settled, UnaccountedComplete: true}, workerstate.ResultChangeNone},
		{workerstate.Facts{Latest: &workerstate.Round{Settled: true}}, workerstate.ResultChangeNone},
		{workerstate.Facts{Latest: &workerstate.Round{}}, workerstate.ResultChangeNone},
		{workerstate.Facts{Latest: settled, ResultUnreadable: true}, workerstate.ResultChangeNone},
	} {
		view := workerstate.Derive(state.facts)
		for _, scope := range api.AllTaskScopeModeValues() {
			for _, chat := range []string{"", "chat"} {
				name := fmt.Sprintf("parser-%d", len(rows))
				rows = append(rows, workerroster.Row{
					Name: name, Agent: "implementer", ScopeMode: string(scope), State: view.State, Reason: view.Reason,
					TakesInstruction: view.Admits(workerstate.OpInstruct), ChildSessionID: chat,
					Result: &workerroster.Result{Handle: "result-" + name},
					ResultOps: workerstate.DeriveResult(state.facts, workerstate.ResultFacts{
						Settled: true, Change: state.change, Reviewable: state.change != workerstate.ResultChangeNone,
					}),
				})
			}
		}
	}
	var out []inject.TurnStateInjectInput
	for i, row := range rows {
		out = append(out, inject.TurnStateInjectInput{Reader: reader, Workers: workerroster.Roster{Rows: rows[i : i+1]}.Vars()})
		for _, other := range rows[i+1:] {
			if row.ChildSessionID == "" || other.ChildSessionID == "" {
				continue
			}
			out = append(out, inject.TurnStateInjectInput{Reader: reader, Workers: workerroster.Roster{Rows: []workerroster.Row{row, other}}.Vars()})
		}
	}
	return out
}
