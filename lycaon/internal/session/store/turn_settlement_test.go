package store

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestTerminalSettlementDoesNotOpenProtectedInput(t *testing.T) {
	s := openTurnSQLStore(t)
	ctx := t.Context()
	sess, err := s.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	run, err := s.Turns.BeginTurn(ctx, TurnStart{SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: TurnOriginUser, InputJSON: `{"text":"fixture"}`, SubmissionIDs: []string{testdbseed.InsertPromptReceipt(t, s.core.db, sess.ID, string(TurnOriginUser))}})
	testutil.FailErr(t, "begin turn", err)
	var sealed string
	testutil.FailErr(t, "read sealed input", s.core.db.QueryRowContext(ctx, "SELECT input_json FROM turns WHERE id=?", run.Turn.ID).Scan(&sealed))
	blocked := filepath.Join(t.TempDir(), "unavailable")
	testutil.FailErr(t, "create inaccessible vault root", os.WriteFile(blocked, []byte("fixture"), 0600))
	s.SetDataDir(blocked)
	if _, err := s.Turns.FinishTurn(ctx, run.Turn.ID, run.Attempt.ID, TurnStatusFailed, "", "", "staging failed"); err == nil {
		t.Fatal("a hydrated read unexpectedly opened the input")
	}
	// A failing head update must also roll back the preceding attempt update.
	_, err = s.core.db.ExecContext(ctx, `CREATE TEMP TRIGGER reject_fenced_head BEFORE UPDATE OF status ON turns
	 BEGIN SELECT RAISE(ABORT, 'fixture: terminal storage unavailable'); END`)
	testutil.FailErr(t, "install write failure", err)
	if err := s.Turns.SettleTurnWithHandoff(ctx, run.Turn.ID, run.Attempt.ID, TurnStatusFailed, false, "", "", "staging failed", ""); err == nil {
		t.Fatal("terminal write unexpectedly succeeded")
	}
	var headBefore, attemptBefore string
	testutil.FailErr(t, "pending state", s.core.db.QueryRowContext(ctx, "SELECT t.status,a.status FROM turns t JOIN turn_attempts a ON t.active_attempt_id=a.id WHERE t.id=?", run.Turn.ID).Scan(&headBefore, &attemptBefore))
	if headBefore != "running" || attemptBefore != "running" {
		t.Fatalf("partial terminal write: %s/%s", headBefore, attemptBefore)
	}
	_, err = s.core.db.ExecContext(ctx, "DROP TRIGGER reject_fenced_head")
	testutil.FailErr(t, "restore write", err)
	testutil.FailErr(t, "settle without prompt body", s.Turns.SettleTurnWithHandoff(ctx, run.Turn.ID, run.Attempt.ID, TurnStatusFailed, false, "", "", "staging failed", ""))
	var head, attempt, cause, after string
	testutil.FailErr(t, "read terminal state", s.core.db.QueryRowContext(ctx, "SELECT t.status,a.status,t.error,t.input_json FROM turns t JOIN turn_attempts a ON t.active_attempt_id=a.id WHERE t.id=?", run.Turn.ID).Scan(&head, &attempt, &cause, &after))
	if head != "failed" || attempt != "failed" || cause != "staging failed" || after != sealed {
		t.Fatal("terminal states, failure or sealed input changed unexpectedly")
	}
	if err := s.Turns.SettleTurnWithHandoff(ctx, run.Turn.ID, run.Attempt.ID, TurnStatusComplete, false, "", "", "", ""); err == nil {
		t.Fatal("a terminal attempt settled twice")
	}
}
