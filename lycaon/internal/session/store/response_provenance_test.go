package store

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestResponseProvenanceImmutableAtSettlementAndAcrossRestart(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "provenance.db")
	sqlDB, err := db.Open(dbPath)
	testutil.FailErr(t, "open db", err)
	testdbseed.InsertProject(t, sqlDB, testdbseed.DefaultProjectID)
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())
	st := NewSQL(sqlDB)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	turn, err := st.Turns.BeginTurn(ctx, TurnStart{
		SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: TurnOriginUser, InputJSON: "{}",
	})
	testutil.FailErr(t, "begin turn", err)

	out1 := ModelOutput{
		ID:            uuid.NewString(),
		TurnAttemptID: turn.Attempt.ID,
		SessionID:     sess.ID,
		Iteration:     1,
		MessageID:     "resp-1",
		RequestID:     "req-1",
		Content:       "Answer 1",
	}
	committed, err := st.Turns.SettleModelOutput(ctx, out1)
	testutil.FailErr(t, "settle output 1", err)

	// 1. Identical replay succeeds idempotently.
	_, err = st.Turns.SettleModelOutput(ctx, committed)
	testutil.FailErr(t, "identical replay of output 1", err)

	// 2. Conflicting replay with same output/message but different RequestID is rejected.
	conflictReq := committed
	conflictReq.RequestID = "req-2"
	if _, err := st.Turns.SettleModelOutput(ctx, conflictReq); !errors.Is(err, ErrResponseProvenanceConflict) {
		t.Fatalf("replay with conflicting RequestID = %v, want ErrResponseProvenanceConflict", err)
	}
	if got, err := LookupCommittedResponseForRequest(ctx, sqlDB, sess.ID, "req-2"); err != nil || got != "" {
		t.Fatalf("conflicting req-2 lookup = (%q, %v), want empty", got, err)
	}

	// 3. Conflicting settlement with same RequestID but different MessageID is rejected.
	conflictResp := ModelOutput{
		ID:            uuid.NewString(),
		TurnAttemptID: turn.Attempt.ID,
		SessionID:     sess.ID,
		Iteration:     2,
		MessageID:     "resp-2",
		RequestID:     "req-1",
		Content:       "Answer 2",
	}
	if _, err := st.Turns.SettleModelOutput(ctx, conflictResp); !errors.Is(err, ErrResponseProvenanceConflict) {
		t.Fatalf("settlement reusing RequestID for different response = %v, want ErrResponseProvenanceConflict", err)
	}

	// 4. Subsequent RecordResponseProvenance cannot overwrite either direction.
	if err := RecordResponseProvenance(ctx, sqlDB, sess.ID, "req-1", "resp-2"); !errors.Is(err, ErrResponseProvenanceConflict) {
		t.Fatalf("overwrite req->resp = %v, want ErrResponseProvenanceConflict", err)
	}
	if err := RecordResponseProvenance(ctx, sqlDB, sess.ID, "req-2", "resp-1"); !errors.Is(err, ErrResponseProvenanceConflict) {
		t.Fatalf("overwrite resp->req = %v, want ErrResponseProvenanceConflict", err)
	}
	testutil.FailErr(t, "identical RecordResponseProvenance replay", RecordResponseProvenance(ctx, sqlDB, sess.ID, "req-1", "resp-1"))

	// 5. Reopen SQLite DB to verify persistence across process restart.
	testutil.FailErr(t, "close db", sqlDB.Close())
	reopened, err := db.Open(dbPath)
	testutil.FailErr(t, "reopen db", err)
	defer func() { _ = reopened.Close() }()

	got, err := LookupCommittedResponseForRequest(ctx, reopened, sess.ID, "req-1")
	testutil.FailErr(t, "lookup after restart", err)
	if got != "resp-1" {
		t.Fatalf("lookup req-1 after restart = %q, want resp-1", got)
	}
	if got2, err := LookupCommittedResponseForRequest(ctx, reopened, sess.ID, "req-2"); err != nil || got2 != "" {
		t.Fatalf("lookup req-2 after restart = (%q, %v), want empty", got2, err)
	}

	// 6. Session cleanup removes both forward and reverse keys.
	testutil.FailErr(t, "forget provenance", ForgetSessionResponseProvenance(ctx, reopened, sess.ID))
	if gotAfter, err := LookupCommittedResponseForRequest(ctx, reopened, sess.ID, "req-1"); err != nil || gotAfter != "" {
		t.Fatalf("lookup after forget = (%q, %v), want empty", gotAfter, err)
	}
}
