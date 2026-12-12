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

func TestInstructWorkerHandlerEnforcesObservedRoundAndPreservesReplay(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newWorkerToolsFixture(t)
	f.deliver(t, "job-1")

	// Turn observed surveyor at round 1 (carried via TurnWorkerRounds; model passes ONLY worker and instructions).
	baseCtx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "coord", ProjectID: testdbseed.DefaultProjectID, ToolCallID: "call-1"},
		Source:   tools.InvocationSource{ActiveRootID: "root-id", Roots: []projectroot.RootRef{{ID: "root-id", Path: f.root, IsPrimary: true}}},
		Turn:     tools.InvocationTurn{TurnWorkerRounds: map[string]int64{"surveyor": 1}},
	}
	raw, err := f.reg.Run(ctx, InstructWorkerTool, map[string]any{"worker": "surveyor", "instructions": "continue audit"}, baseCtx)
	testutil.FailErr(t, "first instruct_worker", err)
	var first workerops.Receipt
	testutil.FailErr(t, "decode first receipt", json.Unmarshal([]byte(raw), &first))
	if first.Outcome != workerops.OutcomeStarted || first.Round != 2 {
		t.Fatalf("first receipt = %+v, want started round 2", first)
	}

	// Replay of the accepted ToolCallID succeeds even though surveyor is now on round 2.
	replayRaw, err := f.reg.Run(ctx, InstructWorkerTool, map[string]any{"worker": "surveyor", "instructions": "continue audit"}, baseCtx)
	testutil.FailErr(t, "replay instruct_worker", err)
	var replayed workerops.Receipt
	testutil.FailErr(t, "decode replay receipt", json.Unmarshal([]byte(replayRaw), &replayed))
	if replayed != first {
		t.Fatalf("replayed receipt = %+v, want %+v", replayed, first)
	}

	// A new tool call carrying the stale observed round 1 after round 2 arrived is refused with StaleRoundError.
	staleCtx := baseCtx
	staleCtx.Identity.ToolCallID = "call-2-stale"
	var staleErr *workerops.StaleRoundError
	if _, err := f.reg.Run(ctx, InstructWorkerTool, map[string]any{"worker": "surveyor", "instructions": "stale sibling"}, staleCtx); !errors.As(err, &staleErr) || staleErr.ExpectedRound != 1 || staleErr.ActualRound != 2 {
		t.Fatalf("stale call err = %v, want StaleRoundError(expected=1, actual=2)", err)
	}
}
