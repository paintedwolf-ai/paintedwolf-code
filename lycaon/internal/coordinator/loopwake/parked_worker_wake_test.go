package loopwake

import (
	"context"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	"testing"
)

// The workflow wake was queued while the parent turn owned the session.
// It becomes non-actionable before a new turn can start.
func TestParkedWorkerWaitSurvivesUndeliveredWorkflowWake(t *testing.T) {
	loop, store, reg := completionWaitFixture(t)
	deps := loopDepsSnapshotForTest(loop)
	deps.WorkerCycleIdle = func(context.Context, *api.Session, string) (bool, error) { return false, nil }
	deps.HostWakeActionable = func(context.Context, HostWakeActionableInput) api.WakeReason { return api.WakeReasonNonActionable }
	loop.SetDeps(deps)
	loop.Nudges.enqueuePending("s1", pendingLoopWake{wake: anchor.PhaseAdvanced, inform: anchor.PhaseAdvanced, seq: loop.Nudges.nextSequence()})
	_, err := reg.Run(t.Context(), "wait", map[string]any{"timeout_ms": 60000, "conditions": []any{map[string]any{"kind": "all_workers_idle"}}}, tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "s1", ProjectID: testdbseed.DefaultProjectID, ToolCallID: "fanout-wait"}, Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}}})
	testutil.FailErr(t, "park explicit parent wait", err)
	before, armed, err := store.ForSession(t.Context(), "s1")
	if err != nil || !armed {
		t.Fatalf("wait not armed: %v", err)
	}
	loop.Waits.OnTurnComplete(t.Context(), "s1", true)
	loop.Nudges.drainPending(t.Context(), "s1", true)
	after, armed, err := store.ForSession(t.Context(), "s1")
	if err != nil || !armed || after.ID != before.ID || !after.Deadline.Equal(before.Deadline) {
		var status, winner string
		_ = store.DB.QueryRowContext(t.Context(), "SELECT status,COALESCE(winner_json,'') FROM wait_leases WHERE id=?", before.ID).Scan(&status, &winner)
		t.Fatalf("undelivered wake consumed parked wait: status=%s winner=%q err=%v", status, winner, err)
	}
}
