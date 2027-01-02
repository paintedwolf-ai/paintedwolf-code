package store

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestRecoveryJournalsPreserveDeviceReplay(t *testing.T) {
	ctx := t.Context()
	st := openTurnSQLStore(t)
	dir := t.TempDir()
	st.SetDataDir(dir)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	const public = `{"text":"ordinary prompt"}`
	private := `{"text":"adjacent public text","content_parts":[{"text":"` + storedCredential + `"}]}`
	sub := PromptSubmission{ID: "journal-submission", SessionID: sess.ID, ProjectID: sess.ProjectID, SubmittedBy: sess.OwnerPersonID, Origin: PromptSubmissionOriginUser, InputDigest: "fixture", InputJSON: public}
	_, _, err = st.Submissions.PutPromptSubmission(ctx, sub)
	testutil.FailErr(t, "put public prompt", err)
	stored, err := st.core.queries.GetPromptSubmission(ctx, sub.ID)
	testutil.FailErr(t, "read newly admitted prompt", err)
	if !strings.HasPrefix(stored.InputJson, `"`+journalPrefix) || strings.Contains(stored.InputJson, "ordinary prompt") {
		t.Fatal("first write retained unclassified prompt text")
	}
	// Model a pre-envelope database by installing legacy SQL rows.
	legacy := sub
	legacy.ID = "earlier-prompt"
	legacy.InputJSON = private
	_, _, err = st.Submissions.PutPromptSubmission(ctx, legacy)
	testutil.FailErr(t, "admit earlier prompt", err)
	oldTurn, err := st.Turns.BeginTurn(ctx, TurnStart{SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: TurnOriginUser, InputJSON: private, SubmissionIDs: []string{testdbseed.InsertPromptReceipt(t, st.DB(), sess.ID, string(TurnOriginUser))}})
	testutil.FailErr(t, "begin earlier turn", err)
	_, err = st.DB().ExecContext(ctx, "UPDATE prompt_submissions SET input_json=? WHERE id=?", private, legacy.ID)
	testutil.FailErr(t, "seed legacy submission", err)
	_, err = st.DB().ExecContext(ctx, "UPDATE turns SET input_json=? WHERE id=?", private, oldTurn.Turn.ID)
	testutil.FailErr(t, "seed legacy turn", err)
	database := st.DB().(*db.Store)
	_, err = database.ExecContext(ctx, "INSERT INTO store_meta(key,value) VALUES('recovery-storage/prompt-inputs-v2','complete')")
	testutil.FailErr(t, "seed earlier writer's completion marker", err)
	dbPath := filepath.Join(db.DataDir(database), "turns.db")
	_, err = db.CheckpointWAL(ctx, database)
	testutil.FailErr(t, "checkpoint fixture", err)
	assertMarker := func(path string, want bool) {
		t.Helper()
		raw, readErr := os.ReadFile(path)
		testutil.FailErr(t, "read physical fixture", readErr)
		if bytes.Contains(raw, []byte("adjacent public text")) != want {
			t.Fatalf("unexpected public marker presence in %s", filepath.Base(path))
		}
	}
	assertMarker(dbPath, true)
	testutil.FailErr(t, "screen historical inputs", MigratePromptRecovery(ctx, st.DB().(*db.Store), dir))
	assertMarker(dbPath, false)
	assertMarker(dbPath+"-wal", false)
	snapshot := filepath.Join(t.TempDir(), "snapshot.db")
	testutil.FailErr(t, "snapshot protected recovery", db.CreateSnapshot(ctx, database, snapshot))
	assertMarker(snapshot, false)
	older, err := st.core.queries.GetPromptSubmission(ctx, legacy.ID)
	testutil.FailErr(t, "read historical admission", err)
	olderTurn, err := st.core.queries.GetTurn(ctx, oldTurn.Turn.ID)
	testutil.FailErr(t, "read historical turn", err)
	for _, value := range []string{older.InputJson, olderTurn.InputJson} {
		if !strings.HasPrefix(value, `"`+journalPrefix) {
			t.Fatal("historical input was not protected")
		}
	}
	changed, err := st.Submissions.UpdateQueuedPromptSubmissionInputs(ctx, []PromptSubmissionInputUpdate{{ID: sub.ID, InputJSON: private}})
	testutil.FailErr(t, "edit prompt", err)
	if !changed {
		t.Fatal("missing queue edit")
	}
	turn, err := st.Turns.BeginTurn(ctx, TurnStart{SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: TurnOriginUser, InputJSON: private, SubmissionIDs: []string{testdbseed.InsertPromptReceipt(t, st.DB(), sess.ID, string(TurnOriginUser))}})
	testutil.FailErr(t, "begin turn", err)
	replay, err := st.Submissions.GetPromptSubmission(ctx, sub.ID)
	testutil.FailErr(t, "reopen same-device prompt", err)
	if replay.InputJSON != private {
		t.Fatal("same-device replay changed input")
	}
	receipt, err := st.core.queries.GetPromptSubmission(ctx, sub.ID)
	testutil.FailErr(t, "read submission", err)
	record, err := st.core.queries.GetTurn(ctx, turn.Turn.ID)
	testutil.FailErr(t, "read turn", err)
	for _, raw := range []string{receipt.InputJson, record.InputJson} {
		if !strings.HasPrefix(raw, `"`+journalPrefix) || strings.Contains(raw, storedCredential) {
			t.Fatal("expected protected recovery input")
		}
	}
	opened, err := st.core.openJournal(t.Context(), "turn", turn.Turn.ID, sess.ProjectID, sess.ID, record.InputJson)
	testutil.FailErr(t, "reopen turn", err)
	if opened != private {
		t.Fatal("same-device turn changed")
	}
	swapped, err := st.core.openJournal(t.Context(), "turn", turn.Turn.ID, sess.ProjectID, sess.ID, receipt.InputJson)
	testutil.FailErr(t, "inspect mismatched envelope", err)
	if swapped != RecoveryReentryJSON {
		t.Fatal("journal accepted a different row's envelope")
	}
	st.SetDataDir(t.TempDir())
	restored, err := st.Submissions.GetPromptSubmission(ctx, sub.ID)
	testutil.FailErr(t, "read restored receipt", err)
	if restored.InputJSON != RecoveryReentryJSON || restored.ID != sub.ID {
		t.Fatal("missing device credential must require re-entry and preserve receipt identity")
	}
	unchanged, err := st.core.openJournal(t.Context(), "submission", sub.ID, sess.ProjectID, sess.ID, public)
	testutil.FailErr(t, "read public input", err)
	if unchanged != public {
		t.Fatal("ordinary restored input changed")
	}
}
