package promptrender

import (
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/workerroster"
	"github.com/lycaon/lycaon/internal/workerstate"
)

type p9OpCase struct {
	state workerstate.State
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
		state workerstate.State
	}{
		{workerstate.Facts{Latest: &workerstate.Round{Settled: true, Reported: true}}, workerstate.Delivered},
		{workerstate.Facts{Latest: &workerstate.Round{}}, workerstate.Working},
		{workerstate.Facts{Latest: &workerstate.Round{DecisionPending: true}}, workerstate.Asking},
	}
	for _, wv := range workerVariants {
		for _, hasCP := range []bool{false, true} {
			for _, change := range workerstate.AllResultChanges {
				for _, accounted := range []bool{false, true} {
					for _, inFlight := range []bool{false, true} {
						ops := workerstate.DeriveResult(wv.facts, workerstate.ResultFacts{
							Settled:           true,
							HasCheckpoint:     hasCP,
							Change:            change,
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
