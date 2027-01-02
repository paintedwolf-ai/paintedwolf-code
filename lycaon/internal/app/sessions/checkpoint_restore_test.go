package sessions

import (
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/authzcontext"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCheckpointRestartRestoresJoinedApproval(t *testing.T) {
	database := testdbfixture.Open(t, "checkpoint-restore.db")
	testdbseed.InsertSession(t, database, "chat", testdbseed.DefaultProjectID)
	saved := hitl.NewSQLStore(database)
	for _, row := range []hitl.StoredCheckpoint{
		{ID: "pending", SessionID: "chat", ProjectID: testdbseed.DefaultProjectID, Kind: api.CheckpointKindToolApproval, Status: api.CheckpointStatusPending, Type: hitl.DecisionTypeApprove, Title: "Pending command", ToolName: "command", CreatedAt: time.Now(), Payload: map[string]any{"coalesce_chat": "chat", "coalesce_grant_key": "pending-key", "joined_count": 3, "joined_tool_call_ids": []any{"call-1", "call-2", "call-3"}}},
	} {
		testutil.FailErr(t, "persist approval before restart", saved.Insert(t.Context(), row))
	}
	checkpoints := hitl.NewCheckpoints(saved, nil, authzcontext.LedgerRecorder{Ledger: &authzcontext.Ledger{Store: authzcontext.NewSQLStore(database)}})
	checkpoints.SetCheckpointExpiry(func() time.Duration { return 0 })
	coalesce := approvalstate.NewToolApprovalCoalesce()
	testutil.FailErr(t, "restore approval checkpoint hooks", wireToolApprovalCheckpointHooks(t.Context(), checkpoints, coalesce, nil, nil))
	if gotCount := coalesce.JoinedCount("chat", "pending-key"); gotCount != 3 {
		t.Fatalf("restored joined_count = %d, want 3", gotCount)
	}
	if gotIDs := coalesce.JoinedToolCallIDs("chat", "pending-key"); !slices.Equal(gotIDs, []string{"call-1", "call-2", "call-3"}) {
		t.Fatalf("restored joined_tool_call_ids = %v, want [call-1 call-2 call-3]", gotIDs)
	}
	action, id, _, _ := coalesce.Begin("chat", "pending-key")
	if action != approvalstate.ToolApprovalCoalesceJoin || id != "pending" {
		t.Fatalf("restart duplicated pending approval: %v,%q", action, id)
	}
}
