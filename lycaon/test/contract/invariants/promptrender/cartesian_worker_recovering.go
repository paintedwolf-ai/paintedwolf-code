package promptrender

import (
	"context"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerroster"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

type recoveringCase struct {
	name     string
	snap     workerops.Snapshot
	recovery workerstate.RecoveryCause
}

// recoveringCases crosses each damage and recovery cause with the rounds and
// changes that alter what the worker still admits.
func recoveringCases() []recoveringCase {
	var out []recoveringCase
	for _, round := range []struct {
		name   string
		latest *workerstate.Round
	}{
		{"none", nil},
		{"held", &workerstate.Round{Held: true}},
		{"paused", &workerstate.Round{RunPaused: true}},
		{"queued", &workerstate.Round{Queued: true}},
		{"running", &workerstate.Round{}},
		{"asking", &workerstate.Round{DecisionPending: true}},
		{"settled", &workerstate.Round{Settled: true, Reported: true}},
	} {
		for _, cause := range []struct {
			name    string
			facts   workerstate.Facts
			results []string
		}{
			{"recovery", workerstate.Facts{Recovery: workerstate.RecoveryNeeded}, nil},
			{"workspace record", workerstate.Facts{Recovery: workerstate.RecordUnavailable}, nil},
			{"instructions", workerstate.Facts{InstructionsUnreadable: true}, nil},
			{"latest job", workerstate.Facts{LatestUnreadable: true}, nil},
			{"unnamed earlier result", workerstate.Facts{ResultUnreadable: true}, nil},
			{"one earlier result", workerstate.Facts{ResultUnreadable: true}, []string{"result-1"}},
			{"two earlier results", workerstate.Facts{ResultUnreadable: true}, []string{"result-1", "result-2"}},
		} {
			for _, shelved := range []bool{false, true} {
				if round.latest == nil && (shelved || cause.facts.LatestUnreadable || cause.facts.ResultUnreadable) {
					continue
				}
				facts := cause.facts
				facts.Latest, facts.ShelvedChanges = round.latest, shelved
				out = append(out, recoveringCase{
					name:     fmt.Sprintf("%s:%s:shelved=%t", cause.name, round.name, shelved),
					snap:     workerops.Snapshot{Facts: facts, View: workerstate.Derive(facts), UnreadableResults: cause.results},
					recovery: facts.Recovery,
				})
			}
		}
	}
	return out
}

func unreadableRosterInputs(reader prompts.Reader) []inject.TurnStateInjectInput {
	cases := recoveringCases()
	out := make([]inject.TurnStateInjectInput, 0, len(cases))
	for _, c := range cases {
		out = append(out, inject.TurnStateInjectInput{
			Reader: reader,
			Workers: workerroster.Roster{Rows: []workerroster.Row{{
				Name: "parser-fix", Agent: "implementer", ScopeMode: "write",
				State: c.snap.View.State, Reason: c.snap.View.Reason,
				UnreadableResults: c.snap.ClearableResults(),
				CancelsRound:      c.snap.View.Admits(workerstate.OpCancel),
			}}}.Vars(),
		})
	}
	return out
}

func runInstructRecoveringMatrix(
	ctx context.Context,
	harness *oarproducers.Harness,
	cells []oarproducers.AuthCell,
	checkRefusal func(label string, cell oarproducers.AuthCell, obs oarproducers.DeliveredRefusalObservation, data map[string]any),
) {
	for _, cell := range cells {
		for _, c := range recoveringCases() {
			if c.snap.View.Admits(workerstate.OpInstruct) {
				continue
			}
			ref := &workerops.Refusal{
				Worker: "parser-fix", Op: workerstate.OpInstruct, View: c.snap.View,
				Recovery: c.recovery, ClearableResults: c.snap.ClearableResults(),
			}
			var reject *toolrejection.ToolReject
			if !errors.As(worker.ToolRejectFromError("instruct_worker", "parser-fix", "", ref), &reject) {
				continue
			}
			obs := harness.ObserveRejectedTool(ctx, cell, "instruct_worker", map[string]any{"worker": "parser-fix"}, reject)
			checkRefusal(fmt.Sprintf("oar/%s:%s (%s)", reject.Code, c.name, cell.Label), cell, obs, reject.Data)
		}
	}
}
