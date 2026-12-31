package promptrender

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/prompts"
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
// and earlier unresolved result counts (none, one, many).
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
