package db

import (
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A stored message opens a source turn exactly when the generated Go
// predicate calls it user intent, across every role, visibility and kind,
// with and without a workflow boundary payload and a compaction checkpoint.
func TestSourceTurnsOpenOnUserIntentMessages(t *testing.T) {
	database := openTestDB(t)
	sessionID := uuid.NewString()
	testdbseed.InsertSession(t, database, sessionID, uuid.NewString())
	var stored, opened int
	ord := int64(0)
	for _, role := range api.AllMessageRoleValues() {
		for _, visibility := range api.AllMessageVisibilityValues() {
			for _, kind := range api.AllMessageKindValues() {
				for _, boundary := range []bool{false, true} {
					for _, compaction := range []bool{false, true} {
						msg := api.Message{Role: role, Visibility: visibility, Kind: kind, CompactionCheckpoint: compaction}
						boundaryJSON := ""
						if boundary {
							msg.WorkflowBoundary = &api.WorkflowBoundaryMeta{}
							boundaryJSON = "{}"
						}
						ord++
						entryID, messageID := uuid.NewString(), uuid.NewString()
						testdbseed.InsertSessionEntry(t, database, entryID, sessionID, ord)
						_, err := database.ExecContext(t.Context(), `
							INSERT INTO messages (id, entry_id, session_id, role, content, origin, authority, trust_tier, kind, visibility, workflow_boundary_json, compaction_checkpoint, ts)
							VALUES (?, ?, ?, ?, 'probe', 'user', 'user', 'trusted', ?, ?, ?, ?, '2026-01-01T00:00:00Z')`,
							messageID, entryID, sessionID, string(role), string(kind), string(visibility), boundaryJSON, compaction)
						if err != nil {
							// The messages table refuses this combination, so no stored row can hold it.
							continue
						}
						stored++
						var turns int
						testutil.FailErr(t, "count source turns", database.QueryRowContext(t.Context(),
							`SELECT COUNT(*) FROM session_source_turns WHERE opening_message_id = ?`, messageID).Scan(&turns))
						if want := api.IsUserIntentMessage(msg); (turns == 1) != want {
							t.Fatalf("%s: opened %d source turns, predicate says %v", fmt.Sprintf("role=%s visibility=%s kind=%s boundary=%v compaction=%v", role, visibility, kind, boundary, compaction), turns, want)
						}
						opened += turns
					}
				}
			}
		}
	}
	if opened == 0 || opened == stored {
		t.Fatalf("stored %d rows and opened %d turns; both outcomes must occur", stored, opened)
	}
}
