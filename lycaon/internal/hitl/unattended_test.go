package hitl_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Work that no person and no agent turn started opens no card of any kind and
// waits for none, not even one that is already open.
func TestUnattendedWorkNeverReachesAPerson(t *testing.T) {
	sqlDB, mgr, sessionID := newTestManager(t)
	ctx := testdbseed.OwnerCaller(t, context.Background(), sqlDB)
	insertSession(t, sqlDB, sessionID)
	approval := hitl.CheckpointRequest{
		SessionID: sessionID, Kind: api.CheckpointKindToolApproval, Type: hitl.DecisionTypeApprove, Title: "Approve command",
		ProposedAction: &hitl.ProposedAction{Invocation: hitl.ActionInvocation{Tool: "command", Args: map[string]any{"command": "echo hi"}}},
	}
	open, err := requestExplicitApprovalCheckpoint(t, ctx, mgr, approval)
	testutil.FailErr(t, "open a card", err)

	wanted := 0
	alone := hitl.WithoutAsking(ctx, func() { wanted++ })
	for name, ask := range map[string]func() error{
		"approval": func() error {
			_, err := requestExplicitApprovalCheckpoint(t, alone, mgr, approval)
			return err
		},
		"review of an edit": func() error {
			_, err := mgr.RequestCheckpoint(alone, hitl.CheckpointRequest{
				SessionID: sessionID, Kind: api.CheckpointKindContentApply, Title: "Review edit",
				ContentApply: &hitl.ContentApplyPayload{Tool: "write", Path: "a.txt", After: "a"},
			})
			return err
		},
		"open card": func() error {
			_, err := hitl.WaitForCheckpoint(alone, mgr, open.CheckpointID)
			return err
		},
	} {
		before := wanted
		if err := ask(); !errors.Is(err, hitl.ErrNobodyToAsk) || wanted != before+1 {
			t.Fatalf("%s: err = %v, reported %d times; want ErrNobodyToAsk reported once", name, err, wanted-before)
		}
	}
	pending, err := mgr.ListPending(ctx, sessionID, nil)
	testutil.FailErr(t, "list pending cards", err)
	if len(pending) != 1 || pending[0].CheckpointID != open.CheckpointID {
		t.Fatalf("pending cards = %+v, want only the one opened before", pending)
	}
}
