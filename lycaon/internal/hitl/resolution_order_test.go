package hitl

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/storedtext"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func resolutionOrderStore(t *testing.T) *SQLStore {
	t.Helper()
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "session", testdbseed.DefaultProjectID)
	return NewSQLStore(database)
}

// ownerAnswer is the host owner answering a checkpoint.
func ownerAnswer(t *testing.T, store *SQLStore) Resolution {
	t.Helper()
	return Resolution{By: authzledger.ResolvedByHuman, PersonID: testdbseed.OwnerID(t, store.db)}
}

func insertOrderCheckpoint(t *testing.T, store *SQLStore, id string) StoredCheckpoint {
	t.Helper()
	row := StoredCheckpoint{
		ID: id, SessionID: "session", ProjectID: testdbseed.DefaultProjectID,
		Kind: api.CheckpointKindToolApproval, Status: DecisionStatusPending, Type: DecisionTypeApprove,
		CreatedAt: time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC),
	}
	testutil.FailErr(t, "insert pending checkpoint", store.Insert(t.Context(), row))
	return row
}

func TestReviewDirectionFollowsResolutionOrderAcrossTimestampTies(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		name := "admission order"
		if reverse {
			name = "reverse admission order"
		}
		t.Run(name, func(t *testing.T) {
			store := resolutionOrderStore(t)
			rows := []StoredCheckpoint{
				insertOrderCheckpoint(t, store, "z-first"),
				insertOrderCheckpoint(t, store, "a-second"),
			}
			if reverse {
				rows[0], rows[1] = rows[1], rows[0]
			}
			for i := range rows {
				_, err := store.resolveCheckpoint(t.Context(), rows[i], DecisionStatusRejected, &DecisionResult{Comments: rows[i].ID}, nil, rows[i].CreatedAt, ownerAnswer(t, store), nil)
				testutil.FailErr(t, "resolve checkpoint", err)
			}
			intent, err := store.queries.CurrentApprovalReviewIntent(t.Context(), "session")
			testutil.FailErr(t, "read latest direction", err)
			if intent.DirectionID != rows[1].ID {
				t.Fatalf("latest direction = %s, want %s", intent.DirectionID, rows[1].ID)
			}
		})
	}
}

func TestResolutionOrderRollsBackAndCascadesWithCheckpoint(t *testing.T) {
	store := resolutionOrderStore(t)
	first := insertOrderCheckpoint(t, store, "first")
	_, err := store.resolveCheckpoint(t.Context(), first, DecisionStatusRejected, &DecisionResult{Comments: "First direction"}, nil, first.CreatedAt, ownerAnswer(t, store), nil)
	testutil.FailErr(t, "resolve first checkpoint", err)
	second := insertOrderCheckpoint(t, store, "second")
	sealErr := errors.New("seal failed")
	_, err = store.resolveCheckpoint(t.Context(), second, DecisionStatusRejected, &DecisionResult{Comments: "Second direction"}, nil, second.CreatedAt, ownerAnswer(t, store),
		func(*sql.Tx, StoredCheckpoint) error { return sealErr })
	if !errors.Is(err, sealErr) {
		t.Fatalf("resolve rollback = %v, want seal error", err)
	}
	intent, err := store.queries.CurrentApprovalReviewIntent(t.Context(), "session")
	testutil.FailErr(t, "read direction after rollback", err)
	if intent.DirectionID != first.ID {
		t.Fatalf("rolled-back direction became current: %s", intent.DirectionID)
	}
	var count int
	testutil.FailErr(t, "read committed ordinals", store.db.QueryRowContext(t.Context(),
		"SELECT count(*) FROM checkpoint_resolution_ordinals").Scan(&count))
	if count != 1 {
		t.Fatalf("resolution ordinals = %d, want one committed decision", count)
	}
	_, err = store.db.ExecContext(t.Context(), "DELETE FROM checkpoints WHERE id = ?", first.ID)
	testutil.FailErr(t, "delete resolved checkpoint", err)
	testutil.FailErr(t, "read remaining ordinals", store.db.QueryRowContext(t.Context(),
		"SELECT count(*) FROM checkpoint_resolution_ordinals").Scan(&count))
	if count != 0 {
		t.Fatalf("orphaned resolution ordinals = %d", count)
	}
}

// The caller still holds the answer as it was given; what the transcript shows
// of it comes from the row that the resolving write screened.
func TestADecisionStampHoldsTheTextAsStored(t *testing.T) {
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "session", testdbseed.DefaultProjectID)
	const token = "orchard-answered-token"
	redact := func(context.Context, string, string) func(string) string {
		return func(text string) string { return strings.ReplaceAll(text, token, "[masked]") }
	}
	testutil.FailErr(t, "install the screening", storedtext.New(database).SetScreener(t.Context(), storedtext.Screener{Redact: redact}))
	store := NewSQLStore(database)
	row := StoredCheckpoint{
		ID: "asked", SessionID: "session", ProjectID: testdbseed.DefaultProjectID,
		Kind: api.CheckpointKindToolApproval, Status: DecisionStatusPending, Type: DecisionTypeApprove,
		Payload: map[string]any{"tool_call_id": "call-1"}, CreatedAt: time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC),
	}
	testutil.FailErr(t, "insert pending checkpoint", store.Insert(t.Context(), row))
	_, err := store.resolveCheckpoint(t.Context(), row, DecisionStatusRejected, &DecisionResult{Comments: "Do not use " + token}, nil, row.CreatedAt, ownerAnswer(t, store), nil)
	testutil.FailErr(t, "resolve checkpoint", err)
	var stamp string
	testutil.FailErr(t, "read the stamp", store.db.QueryRowContext(t.Context(), "SELECT decision_json FROM checkpoint_decision_stamps").Scan(&stamp))
	if strings.Contains(stamp, token) || !strings.Contains(stamp, "[masked]") {
		t.Fatalf("the stamp holds %s", stamp)
	}
}
