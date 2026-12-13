package worker

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerops"
)

func TestInstructWorkerHandlerEnforcesObservedRosterAndPreservesReplay(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("known round, replay, stale newer round, absent worker, and unreadable roster", func(t *testing.T) {
		f := newWorkerToolsFixture(t)
		f.deliver(t, "job-1")

		// Turn observed surveyor at round 1 (model passes ONLY worker and instructions).
		baseCtx := tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "coord", ProjectID: testdbseed.DefaultProjectID, ToolCallID: "call-1"},
			Source:   tools.InvocationSource{ActiveRootID: "root-id", Roots: []projectroot.RootRef{{ID: "root-id", Path: f.root, IsPrimary: true}}},
			Turn:     tools.InvocationTurn{TurnWorkerRoster: tools.TurnWorkerRoster{Known: true, Rounds: map[string]int64{"surveyor": 1}}},
		}
		raw, err := f.reg.Run(ctx, InstructWorkerTool, map[string]any{"worker": "surveyor", "instructions": "continue audit"}, baseCtx)
		testutil.FailErr(t, "first instruct_worker", err)
		var first workerops.Receipt
		testutil.FailErr(t, "decode first receipt", json.Unmarshal([]byte(raw), &first))
		if first.Outcome != workerops.OutcomeStarted || first.Round != 2 {
			t.Fatalf("first receipt = %+v, want started round 2", first)
		}

		// Replay of the accepted ToolCallID succeeds even after surveyor moved to round 2 and even if roster is unreadable.
		replayCtx := baseCtx
		replayCtx.Turn.TurnWorkerRoster = tools.TurnWorkerRoster{Unreadable: true}
		replayRaw, err := f.reg.Run(ctx, InstructWorkerTool, map[string]any{"worker": "surveyor", "instructions": "continue audit"}, replayCtx)
		testutil.FailErr(t, "replay instruct_worker", err)
		var replayed workerops.Receipt
		testutil.FailErr(t, "decode replay receipt", json.Unmarshal([]byte(replayRaw), &replayed))
		if replayed != first {
			t.Fatalf("replayed receipt = %+v, want %+v", replayed, first)
		}

		// New tool call with stale observed round 1 after round 2 arrived -> StaleRoundChanged.
		staleCtx := baseCtx
		staleCtx.Identity.ToolCallID = "call-2-stale"
		var staleErr *workerops.StaleRoundError
		if _, err := f.reg.Run(ctx, InstructWorkerTool, map[string]any{"worker": "surveyor", "instructions": "stale sibling"}, staleCtx); !errors.As(err, &staleErr) || staleErr.Reason != workerops.StaleRoundChanged || staleErr.ExpectedRound != 1 || staleErr.ActualRound != 2 {
			t.Fatalf("stale call err = %v, want StaleRoundChanged(expected=1, actual=2)", err)
		}

		// Failed affordance read (Unreadable: true) with a new tool call -> StaleRoundUnreadable (must NOT target unobserved round 2).
		unreadableCtx := baseCtx
		unreadableCtx.Identity.ToolCallID = "call-3-unreadable"
		unreadableCtx.Turn.TurnWorkerRoster = tools.TurnWorkerRoster{Unreadable: true}
		staleErr = nil
		if _, err := f.reg.Run(ctx, InstructWorkerTool, map[string]any{"worker": "surveyor", "instructions": "blind steer"}, unreadableCtx); !errors.As(err, &staleErr) || staleErr.Reason != workerops.StaleRoundUnreadable || staleErr.ActualRound != 2 {
			t.Fatalf("unreadable roster err = %v, want StaleRoundUnreadable(actual=2)", err)
		}

		// Worker absent from known observed roster (appeared after request construction) -> StaleRoundUnobserved.
		absentCtx := baseCtx
		absentCtx.Identity.ToolCallID = "call-4-absent"
		absentCtx.Turn.TurnWorkerRoster = tools.TurnWorkerRoster{Known: true, Rounds: map[string]int64{}}
		staleErr = nil
		if _, err := f.reg.Run(ctx, InstructWorkerTool, map[string]any{"worker": "surveyor", "instructions": "unobserved worker"}, absentCtx); !errors.As(err, &staleErr) || staleErr.Reason != workerops.StaleRoundUnobserved || staleErr.ActualRound != 2 {
			t.Fatalf("absent worker err = %v, want StaleRoundUnobserved(actual=2)", err)
		}
	})

	t.Run("roundless worker observed at 0 acquiring round 1 before dispatch is refused", func(t *testing.T) {
		f := newWorkerToolsFixture(t)
		// Turn compiled while surveyor had 0 rounds (ordinal 0), then round 1 arrived before dispatch.
		f.deliver(t, "job-1")
		ctxRoundless := tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "coord", ProjectID: testdbseed.DefaultProjectID, ToolCallID: "call-roundless"},
			Source:   tools.InvocationSource{ActiveRootID: "root-id", Roots: []projectroot.RootRef{{ID: "root-id", Path: f.root, IsPrimary: true}}},
			Turn:     tools.InvocationTurn{TurnWorkerRoster: tools.TurnWorkerRoster{Known: true, Rounds: map[string]int64{"surveyor": 0}}},
		}
		var staleErr *workerops.StaleRoundError
		if _, err := f.reg.Run(ctx, InstructWorkerTool, map[string]any{"worker": "surveyor", "instructions": "first instruction"}, ctxRoundless); !errors.As(err, &staleErr) || staleErr.Reason != workerops.StaleRoundChanged || staleErr.ExpectedRound != 0 || staleErr.ActualRound != 1 {
			t.Fatalf("roundless->round1 err = %v, want StaleRoundChanged(expected=0, actual=1)", err)
		}
	})
}
