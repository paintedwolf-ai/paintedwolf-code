package submissions

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/promptstate"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestHostReceiptSurvivesUpgradeAndRetriesExactlyOnce(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "store.db")
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "upgrade-corpus", "1.0.2", "store.db"))
	testutil.FailErr(t, "read released store", err)
	testutil.FailErr(t, "copy released store", os.WriteFile(path, raw, 0o600))
	source, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open released store", err)
	_, err = source.ExecContext(ctx, `
		INSERT INTO projects(id,last_opened_at,created_at) VALUES('project',strftime('%Y-%m-%dT%H:%M:%SZ','now'),strftime('%Y-%m-%dT%H:%M:%SZ','now'));
		INSERT INTO sessions(id,project_id,owner_person_id,posture,created_at,activity_at,updated_at)
		VALUES('chat','project',(SELECT id FROM people WHERE role='owner'),'build',strftime('%Y-%m-%dT%H:%M:%SZ','now'),strftime('%Y-%m-%dT%H:%M:%SZ','now'),strftime('%Y-%m-%dT%H:%M:%SZ','now'));`)
	testutil.FailErr(t, "seed session", err)
	id := uuid.NewString()
	signal := &promptinput.HostSignal{Kind: api.MessageKindHostLoopWake, ID: "event"}
	in := promptinput.Input{TurnKind: turnkind.HostSignal, SubmissionID: id, Text: "check", WorkerJobID: "job",
		ArtifactIDs: []string{"a", "b"}, WritePinGlobs: []string{"src/*"}, HostSignal: signal, ProseFinish: true}
	// The operation digest covers the encoded request before admission.
	request := fmt.Sprintf(`{"submission_id":%q,"worker_job_id":"job","text":"check","artifact_ids":["a","b"],"write_pin_globs":["src/*"],"host_signal":{"kind":"host_loop_wake","id":"event"},"prose_finish":true}`, id)
	for _, sample := range []struct {
		in    promptinput.Input
		bytes string
	}{
		{in, request},
		{promptinput.Input{TurnKind: turnkind.HostSignal, HostSignal: signal, ArtifactIDs: []string{}},
			`{"text":"","host_signal":{"kind":"host_loop_wake","id":"event"}}`},
	} {
		got, err := json.Marshal(hostReceipt{Input: sample.in})
		testutil.FailErr(t, "encode operation", err)
		if string(got) != sample.bytes {
			t.Fatalf("receipt bytes %s, want %s", got, sample.bytes)
		}
	}
	digest := sha256.Sum256([]byte(`{"session_id":"chat","request":` + request + `}`))
	identity := hex.EncodeToString(digest[:])
	_, err = source.ExecContext(ctx, `INSERT INTO prompt_submissions
		(id,session_id,admission_seq,project_id,input_digest,input_json,status,created_at,origin)
		VALUES(?,'chat',1,'project',?,?,'queued',strftime('%Y-%m-%dT%H:%M:%SZ','now'),'loop_wake')`, id, identity, request)
	testutil.FailErr(t, "seed released receipt", err)
	testutil.FailErr(t, "close released store", source.Close())
	testutil.FailErr(t, "upgrade receipt", db.UpgradeStaged(ctx, path))
	database := testdbfixture.OpenPath(t, path)
	testutil.FailErr(t, "seal migrated inputs", store.MigratePromptRecovery(ctx, database, db.DataDir(database)))
	st := store.NewSQL(database)
	svc := newAuthorshipService(t, st, "")
	execute := svc.execute
	calls := 0
	svc.execute = func(ctx context.Context, turn lifecycle.Turn, session string, restored promptinput.Input, lock *promptstate.Lock) (*promptresult.Result, error) {
		calls++
		if !restored.IsHostTurn() || restored.HostSignalID() != signal.ID || restored.SubmissionID != id {
			t.Error("restored turn lost its host or operation identity")
		}
		if len(restored.WritePinGlobs) != len(in.WritePinGlobs) {
			t.Errorf("restored write scope = %q, want %q", restored.WritePinGlobs, in.WritePinGlobs)
		} else {
			for i := range in.WritePinGlobs {
				if restored.WritePinGlobs[i] != in.WritePinGlobs[i] {
					t.Errorf("restored WritePinGlobs[%d] = %q, want %q", i, restored.WritePinGlobs[i], in.WritePinGlobs[i])
				}
			}
		}
		return execute(ctx, turn, session, restored, lock)
	}
	retry := func(input promptinput.Input) error {
		_, err := svc.HostTurnWithAdmission(ctx, "chat", store.PromptSubmissionOriginLoopWake, input, nil)
		return err
	}
	invalid := in
	invalid.TurnKind = turnkind.User
	if err := retry(invalid); err == nil {
		t.Fatal("inconsistent host receipt admitted")
	}
	testutil.FailErr(t, "execute upgraded operation", retry(in))
	testutil.FailErr(t, "retry upgraded operation", retry(in))
	modified := in
	modified.WritePinGlobs = nil
	var conflict *store.PromptSubmissionConflictError
	if err := retry(modified); !errors.As(err, &conflict) {
		t.Fatalf("changed scope returned %v, want conflict", err)
	}
	row, err := st.Submissions.GetPromptSubmission(ctx, id)
	testutil.FailErr(t, "read upgraded receipt", err)
	if row.InputDigest != identity || row.Status != store.PromptSubmissionComplete || calls != 1 {
		t.Fatalf("receipt digest %s, status %s, executions %d", row.InputDigest, row.Status, calls)
	}
}
