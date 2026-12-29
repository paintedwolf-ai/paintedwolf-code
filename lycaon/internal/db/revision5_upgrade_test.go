package db

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db/migrations"
	"github.com/lycaon/lycaon/internal/testutil"
)

const revision5LedgerID = "source-manifests-and-command-records"

// releasedRevision4Store copies the 1.0.2 corpus, the newest shipped shape, and
// adds a project and session owned by its recorded person.
func releasedRevision4Store(t *testing.T, path string) *sql.DB {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(corpusDir(), "1.0.2", "store.db"))
	testutil.FailErr(t, "read released store", err)
	testutil.FailErr(t, "copy released store", os.WriteFile(path, raw, 0o600))
	source, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open released store", err)
	_, err = source.ExecContext(t.Context(), `
		INSERT INTO projects(id,last_opened_at,created_at) VALUES('fixture-project','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z');
		INSERT INTO sessions(id,project_id,owner_person_id,posture,created_at,activity_at,updated_at) VALUES('fixture-session','fixture-project',(SELECT id FROM people WHERE role='owner'),'build','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z');`)
	testutil.FailErr(t, "seed released session", err)
	released, err := inspectSchema(t.Context(), source)
	testutil.FailErr(t, "inspect released store", err)
	if released != releasedBaseline(t, 4) {
		t.Fatalf("released store is %+v, not the registered revision-4 source", released)
	}
	return source
}

func TestRevision5UpgradesEveryReleasedStore(t *testing.T) {
	testutil.SkipIfRace(t, "single-goroutine corpus replay; test:full runs it")
	for _, version := range []string{"1.0.0", "1.0.1", "1.0.2"} {
		t.Run(version, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(corpusDir(), version, "store.db"))
			testutil.FailErr(t, "read immutable released store", err)
			path := filepath.Join(t.TempDir(), "store.db")
			testutil.FailErr(t, "copy released store", os.WriteFile(path, raw, 0o600))
			released, err := sql.Open("sqlite", path)
			testutil.FailErr(t, "open released store", err)
			var roots int
			testutil.FailErr(t, "count released roots", released.QueryRow(`SELECT count(*) FROM project_roots`).Scan(&roots))
			testutil.FailErr(t, "close released store", released.Close())
			testutil.FailErr(t, "upgrade complete registered route", UpgradeStaged(t.Context(), path))
			testutil.FailErr(t, "reopen complete registered route", UpgradeStaged(t.Context(), path))
			upgraded, err := sql.Open("sqlite", path)
			testutil.FailErr(t, "read upgraded released store", err)
			defer upgraded.Close()
			diff, err := BaselineShapeDiff(t.Context(), upgraded)
			testutil.FailErr(t, "compare released route with complete fresh target", err)
			if len(diff) != 0 {
				t.Fatalf("released route shape differs: %v", diff)
			}
			var count int
			testutil.FailErr(t, "read migration ledger", upgraded.QueryRow(`SELECT count(*) FROM schema_migrations WHERE id=? AND from_revision=4 AND to_revision=5`, revision5LedgerID).Scan(&count))
			if count != 1 {
				t.Fatalf("revision 5 applied %d times", count)
			}
			testutil.FailErr(t, "no fabricated executions", upgraded.QueryRow(`SELECT count(*) FROM invocation_program_executions`).Scan(&count))
			if count != 0 {
				t.Fatal("upgrade fabricated host executions")
			}
			assertOutsideUpgrade(t, upgraded, roots)
		})
	}
}

func TestRevision5KeepsRetainedAuthorityStructured(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	source := releasedRevision4Store(t, path)
	const retained = `{"approval_plan":{"id":"plan","action_digest":"semantic","stage":"pre_dial","recommended_option_id":"once","options":[{"id":"once","authority":[{"kind":"direct_ip_permit","session_id":"fixture-session","tool_call_id":"actual-model-call","action_digest":"semantic","direct_ip_lease":{"ActionDigest":"semantic","RequestDigest":"requested","ConfinementDigest":"confined","ChatConfinementDigest":"","DeclaredDestinations":["fixture.invalid"],"CommandSummary":"fixture"}}]}]}}`
	_, err := source.ExecContext(t.Context(), `INSERT INTO checkpoints(id,session_id,project_id,kind,status,created_at,payload_json,result_json) VALUES('fixture-checkpoint','fixture-session','fixture-project','tool_approval','pending','2026-01-01T00:00:00Z',?,'')`, retained)
	testutil.FailErr(t, "seed retained once metadata", err)
	testutil.FailErr(t, "close source", source.Close())
	testutil.FailErr(t, "upgrade released source", UpgradeStaged(t.Context(), path))
	upgraded, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "read upgraded store", err)
	defer upgraded.Close()
	var raw string
	var guidance bool
	testutil.FailErr(t, "read migrated checkpoint", upgraded.QueryRow(`SELECT payload_json,carries_guidance FROM checkpoints WHERE id='fixture-checkpoint'`).Scan(&raw, &guidance))
	if guidance {
		t.Fatal("empty checkpoint result acquired guidance")
	}
	var payload struct {
		Plan struct {
			Options []struct {
				Authority []struct {
					Kind  string `json:"kind"`
					Grant *struct {
						Scope  string `json:"scope"`
						Permit *struct {
							Identity struct {
								ExecutionID *string `json:"execution_id"`
								ToolCallID  string  `json:"tool_call_id"`
							} `json:"identity"`
							ActionDigest string `json:"action_digest"`
						} `json:"permit"`
					} `json:"grant"`
				} `json:"authority"`
			} `json:"options"`
		} `json:"approval_plan"`
	}
	testutil.FailErr(t, "decode migrated checkpoint", json.Unmarshal([]byte(raw), &payload))
	delta := payload.Plan.Options[0].Authority[0]
	if delta.Kind != "grant" || delta.Grant == nil || delta.Grant.Scope != "once" || delta.Grant.Permit == nil ||
		delta.Grant.Permit.Identity.ExecutionID == nil || *delta.Grant.Permit.Identity.ExecutionID != "" ||
		delta.Grant.Permit.Identity.ToolCallID != "actual-model-call" || delta.Grant.Permit.ActionDigest != "semantic" {
		t.Fatalf("retained authority acquired native identity or changed model meaning: %s", raw)
	}
	var format, digest, body string
	testutil.FailErr(t, "read retained authority columns", upgraded.QueryRow(`SELECT authority_format,authority_digest,authority_body FROM checkpoints WHERE id='fixture-checkpoint'`).Scan(&format, &digest, &body))
	if format != "" || digest != "" || body != "" {
		t.Fatal("retained structured authority acquired a native format")
	}
}

func TestRevision5AdmitsLinksAndKeepsSourceIdentities(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	source := releasedRevision4Store(t, path)
	_, err := source.ExecContext(t.Context(), `INSERT INTO source_files(id,project_id,entry_kind,created_ts) VALUES('kept-file','fixture-project','file','2026-01-01T00:00:00Z')`)
	testutil.FailErr(t, "seed source identity", err)
	if _, err := source.ExecContext(t.Context(), `INSERT INTO source_files(id,project_id,entry_kind,created_ts) VALUES('early-link','fixture-project','link','2026-01-01T00:00:00Z')`); err == nil {
		t.Fatal("revision 4 accepted a link entry")
	}
	testutil.FailErr(t, "close source", source.Close())
	testutil.FailErr(t, "upgrade released source", UpgradeStaged(t.Context(), path))
	upgraded, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open upgraded store", err)
	defer upgraded.Close()
	var kind string
	testutil.FailErr(t, "read retained source identity", upgraded.QueryRow(`SELECT entry_kind FROM source_files WHERE id='kept-file'`).Scan(&kind))
	if kind != "file" {
		t.Fatalf("retained entry kind = %q", kind)
	}
	_, err = upgraded.Exec(`INSERT INTO source_files(id,project_id,entry_kind,created_ts) VALUES('new-link','fixture-project','link','2026-01-01T00:00:00Z')`)
	testutil.FailErr(t, "record link entry after upgrade", err)
}

func TestRevision5ProgressRowsUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	source := releasedRevision4Store(t, path)
	longLabel := strings.Repeat("x", 600)
	_, err := source.ExecContext(t.Context(), `
		INSERT INTO sessions(id,project_id,owner_person_id,posture,created_at,activity_at,updated_at) VALUES
			('sess-goal-a','fixture-project',(SELECT id FROM people WHERE role='owner'),'build','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z'),
			('sess-goal-b','fixture-project',(SELECT id FROM people WHERE role='owner'),'build','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z'),
			('sess-checklist','fixture-project',(SELECT id FROM people WHERE role='owner'),'build','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z'),
			('sess-long','fixture-project',(SELECT id FROM people WHERE role='owner'),'build','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z'),
			('sess-empty','fixture-project',(SELECT id FROM people WHERE role='owner'),'build','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z');
		INSERT INTO session_progress(session_id,workflow_run_id,content,updated_at) VALUES
			('sess-goal-a','run-a',char(35,32)||'Goal'||char(10,10)||'Goal A'||char(10,10,35,35,32)||'Progress'||char(10)||'- [ ] Shared step','2026-01-01T00:00:00Z'),
			('sess-goal-b','run-b',char(35,32)||'Goal'||char(10,10)||'Goal B'||char(10,10,35,35,32)||'Progress'||char(10)||'- [ ] Shared step','2026-01-01T00:00:00Z'),
			('sess-checklist','run-1',char(35,32)||'Goal'||char(10,10)||'Ship'||char(10,10,35,35,32)||'Progress'||char(10)||'- [x] First'||char(10)||'- [ ] Second'||char(10)||'- [~] Third'||char(10)||'- [>] Optional','2026-01-01T00:00:00Z'),
			('sess-long','run-long','- [ ] '||?,'2026-01-01T00:00:00Z'),
			('sess-empty','run-empty',char(35,32)||'Goal'||char(10,10)||'Empty'||char(10,10,35,35,32)||'Progress'||char(10),'2026-01-01T00:00:00Z');`,
		longLabel)
	testutil.FailErr(t, "seed released progress rows", err)
	testutil.FailErr(t, "close source", source.Close())
	testutil.FailErr(t, "upgrade released source", UpgradeStaged(t.Context(), path))
	testutil.FailErr(t, "restart upgraded store", UpgradeStaged(t.Context(), path))
	upgraded, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open upgraded store", err)
	defer upgraded.Close()

	var docVer, nextSeq int64
	testutil.FailErr(t, "read migrated checklist header", upgraded.QueryRow(`SELECT document_version, next_item_seq FROM session_progress WHERE session_id='sess-checklist'`).Scan(&docVer, &nextSeq))
	if docVer != 1 || nextSeq != 5 {
		t.Fatalf("checklist header docVer=%d nextSeq=%d, want 1 and 5", docVer, nextSeq)
	}
	type itemRow struct {
		id, state, label string
		ord              int64
	}
	readItems := func(sessID string) []itemRow {
		rows, qErr := upgraded.Query(`SELECT item_id, ord, state, label FROM session_progress_items WHERE session_id=? ORDER BY ord`, sessID)
		testutil.FailErr(t, "query items "+sessID, qErr)
		defer rows.Close()
		var out []itemRow
		for rows.Next() {
			var r itemRow
			testutil.FailErr(t, "scan item "+sessID, rows.Scan(&r.id, &r.ord, &r.state, &r.label))
			out = append(out, r)
		}
		testutil.FailErr(t, "rows err "+sessID, rows.Err())
		return out
	}
	wantChecklist := []itemRow{
		{id: "p1", ord: 0, state: "done", label: "First"},
		{id: "p2", ord: 1, state: "pending", label: "Second"},
		{id: "p3", ord: 2, state: "na", label: "Third"},
		{id: "p4", ord: 3, state: "optional", label: "Optional"},
	}
	if got := readItems("sess-checklist"); len(got) != len(wantChecklist) {
		t.Fatalf("checklist items=%+v, want %+v", got, wantChecklist)
	} else {
		for i := range wantChecklist {
			if got[i] != wantChecklist[i] {
				t.Fatalf("checklist[%d]=%+v, want %+v", i, got[i], wantChecklist[i])
			}
		}
	}
	for _, sessID := range []string{"sess-goal-a", "sess-goal-b"} {
		got := readItems(sessID)
		if len(got) != 1 || got[0] != (itemRow{id: "p1", ord: 0, state: "pending", label: "Shared step"}) {
			t.Fatalf("%s items=%+v", sessID, got)
		}
	}
	gotLong := readItems("sess-long")
	if len(gotLong) != 1 || gotLong[0].label != longLabel {
		t.Fatalf("long label truncated: len=%d want %d", len(gotLong[0].label), len(longLabel))
	}
	testutil.FailErr(t, "read empty checklist header", upgraded.QueryRow(`SELECT document_version, next_item_seq FROM session_progress WHERE session_id='sess-empty'`).Scan(&docVer, &nextSeq))
	if docVer != 1 || nextSeq != 1 || len(readItems("sess-empty")) != 0 {
		t.Fatalf("empty checklist docVer=%d nextSeq=%d", docVer, nextSeq)
	}
}

// A store claiming revision 5 with the revision-4 shape is an unknown shape:
// planning refuses it and leaves its bytes untouched.
func TestRevision5ClaimWithoutItsShapeIsRefusedWithoutMutation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	source := releasedRevision4Store(t, path)
	released, err := inspectSchema(t.Context(), source)
	testutil.FailErr(t, "inspect released store", err)
	_, err = source.ExecContext(t.Context(), `PRAGMA user_version=5`)
	testutil.FailErr(t, "claim revision 5", err)
	testutil.FailErr(t, "close source", source.Close())
	before, err := os.ReadFile(path)
	testutil.FailErr(t, "read source bytes", err)
	var incompatible *StoreIncompatibleError
	if err := UpgradeStaged(t.Context(), path); !errors.As(err, &incompatible) || incompatible.Reason != RecoveryReasonSchemaMismatch || incompatible.StoreSchemaVersion != 5 {
		t.Fatalf("revision 5 claim was not refused as a schema mismatch: %v", err)
	}
	after, err := os.ReadFile(path)
	testutil.FailErr(t, "read refused bytes", err)
	if !bytes.Equal(before, after) {
		t.Fatal("refused store was mutated")
	}
	if _, err := PlanSchemaUpgrade(t.Context(), migrations.Baseline{Revision: 5, Shape: released.Shape}); !errors.Is(err, migrations.ErrUnsupported) {
		t.Fatalf("revision 5 claim planned: %v", err)
	}
}

func TestRevision5UpgradesRunningAndInterruptedInvocationReceipts(t *testing.T) {
	t.Run("mid_call_running_rows", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "store.db")
		source := releasedRevision4Store(t, path)
		_, err := source.ExecContext(t.Context(), `
			INSERT INTO invocation_receipts (
				id, project_id, session_id, tool_call_id, tool_name, contract_digest, args_digest,
				owner, lifecycle, reversibility, evidence_policy, recovery_policy,
				status, invoked, failure_retryable, started_at
			) VALUES
				('run-read', 'fixture-project', 'fixture-session', 'tc-1', 'read', 'cd', 'ad', 'filesystem', 'read_only', 'reversible', 'result', 'none', 'running', 0, 0, '2026-01-01T00:00:01Z'),
				('run-write', 'fixture-project', 'fixture-session', 'tc-2', 'write', 'cd', 'ad', 'filesystem', 'effect_attempt', 'reversible', 'attempt', 'abandon', 'running', 0, 0, '2026-01-01T00:00:02Z'),
				('done-write', 'fixture-project', 'fixture-session', 'tc-3', 'write', 'cd', 'ad', 'filesystem', 'effect_attempt', 'reversible', 'attempt', 'abandon', 'completed', 1, 0, '2026-01-01T00:00:03Z'),
				('rej-write', 'fixture-project', 'fixture-session', 'tc-4', 'write', 'cd', 'ad', 'filesystem', 'effect_attempt', 'reversible', 'attempt', 'abandon', 'rejected', 0, 0, '2026-01-01T00:00:04Z')`)
		testutil.FailErr(t, "seed running receipts", err)
		testutil.FailErr(t, "close source", source.Close())

		testutil.FailErr(t, "upgrade released store", UpgradeStaged(t.Context(), path))
		upgraded, err := sql.Open("sqlite", path)
		testutil.FailErr(t, "open upgraded store", err)
		defer upgraded.Close()

		q := New(upgraded)
		for _, id := range []string{"run-read", "run-write"} {
			row, err := q.GetInvocationReceipt(t.Context(), id)
			testutil.FailErr(t, "read upgraded running "+id, err)
			if row.OwnerStarted != 1 || row.Invoked.Valid {
				t.Fatalf("%s after upgrade = (owner_started=%d, invoked=%+v), want (1, NULL)", id, row.OwnerStarted, row.Invoked)
			}
		}
		doneRow, err := q.GetInvocationReceipt(t.Context(), "done-write")
		testutil.FailErr(t, "read done-write", err)
		if doneRow.OwnerStarted != 1 || !doneRow.Invoked.Valid || doneRow.Invoked.Int64 != 1 {
			t.Fatalf("done-write = (owner_started=%d, invoked=%+v), want (1, 1)", doneRow.OwnerStarted, doneRow.Invoked)
		}
		rejRow, err := q.GetInvocationReceipt(t.Context(), "rej-write")
		testutil.FailErr(t, "read rej-write", err)
		if rejRow.OwnerStarted != 0 || !rejRow.Invoked.Valid || rejRow.Invoked.Int64 != 0 {
			t.Fatalf("rej-write = (owner_started=%d, invoked=%+v), want (0, 0)", rejRow.OwnerStarted, rejRow.Invoked)
		}

		// Boot recovery after upgrade settles both running rows with unknown invoked
		// and retryability from each row's recovery_policy.
		count, err := q.InterruptRunningInvocationReceipts(t.Context(), sql.NullString{String: "2026-01-01T00:01:00Z", Valid: true})
		testutil.FailErr(t, "interrupt upgraded running receipts", err)
		if count != 2 {
			t.Fatalf("interrupted = %d, want 2", count)
		}
		readRow, err := q.GetInvocationReceipt(t.Context(), "run-read")
		testutil.FailErr(t, "read recovered run-read", err)
		if readRow.Status != "interrupted" || readRow.OwnerStarted != 1 || readRow.Invoked.Valid || readRow.FailureRetryable != 1 {
			t.Fatalf("run-read after recovery = %+v, want interrupted owner_started=1 invoked=NULL retryable=1", readRow)
		}
		writeRow, err := q.GetInvocationReceipt(t.Context(), "run-write")
		testutil.FailErr(t, "read recovered run-write", err)
		if writeRow.Status != "interrupted" || writeRow.OwnerStarted != 1 || writeRow.Invoked.Valid || writeRow.FailureRetryable != 0 {
			t.Fatalf("run-write after recovery = %+v, want interrupted owner_started=1 invoked=NULL retryable=0", writeRow)
		}
	})

	t.Run("already_recovered_interrupted_rows", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "store.db")
		source := releasedRevision4Store(t, path)
		_, err := source.ExecContext(t.Context(), `
			INSERT INTO invocation_receipts (
				id, project_id, session_id, tool_call_id, tool_name, contract_digest, args_digest,
				owner, lifecycle, reversibility, evidence_policy, recovery_policy,
				status, invoked, evidence_kind, failure_code, failure_class, failure_retryable,
				failure_owner_ref, started_at, settled_at
			) VALUES
				('int-read', 'fixture-project', 'fixture-session', 'tc-1', 'read', 'cd', 'ad', 'filesystem', 'read_only', 'reversible', 'result', 'none', 'interrupted', 0, 'recovery', 'TOOL_OWNER_INTERRUPTED', 'interrupted', 1, 'filesystem', '2026-01-01T00:00:01Z', '2026-01-01T00:00:05Z'),
				('int-write', 'fixture-project', 'fixture-session', 'tc-2', 'write', 'cd', 'ad', 'filesystem', 'effect_attempt', 'reversible', 'attempt', 'abandon', 'interrupted', 0, 'recovery', 'TOOL_OWNER_INTERRUPTED', 'interrupted', 1, 'filesystem', '2026-01-01T00:00:02Z', '2026-01-01T00:00:05Z')`)
		testutil.FailErr(t, "seed interrupted receipts", err)
		testutil.FailErr(t, "close source", source.Close())

		testutil.FailErr(t, "upgrade released store", UpgradeStaged(t.Context(), path))
		upgraded, err := sql.Open("sqlite", path)
		testutil.FailErr(t, "open upgraded store", err)
		defer upgraded.Close()

		q := New(upgraded)
		readRow, err := q.GetInvocationReceipt(t.Context(), "int-read")
		testutil.FailErr(t, "read upgraded int-read", err)
		if readRow.OwnerStarted != 1 || readRow.Invoked.Valid || readRow.FailureRetryable != 1 {
			t.Fatalf("int-read after upgrade = %+v, want owner_started=1 invoked=NULL retryable=1", readRow)
		}
		writeRow, err := q.GetInvocationReceipt(t.Context(), "int-write")
		testutil.FailErr(t, "read upgraded int-write", err)
		if writeRow.OwnerStarted != 1 || writeRow.Invoked.Valid || writeRow.FailureRetryable != 0 {
			t.Fatalf("int-write after upgrade = %+v, want owner_started=1 invoked=NULL retryable=0", writeRow)
		}
	})
}

func TestRevision5UpgradesInterruptedRepeatFlagForRanCalls(t *testing.T) {
	type caseSpec struct {
		name             string
		status           string
		recoveryPolicy   string
		failureCode      string
		failureClass     string
		invoked          int
		initialRetryable int
		wantInvokedValid bool
		wantInvoked      int64
		wantOwnerStarted int64
		wantRetryable    int64
	}
	cases := []caseSpec{
		{
			name: "ran_interrupted_write", status: "interrupted", recoveryPolicy: "abandon",
			failureCode: "TOOL_OWNER_INTERRUPTED", failureClass: "interrupted",
			invoked: 1, initialRetryable: 1, wantInvokedValid: false, wantOwnerStarted: 1, wantRetryable: 0,
		},
		{
			name: "ran_interrupted_none", status: "interrupted", recoveryPolicy: "none",
			failureCode: "TOOL_OWNER_INTERRUPTED", failureClass: "interrupted",
			invoked: 1, initialRetryable: 1, wantInvokedValid: false, wantOwnerStarted: 1, wantRetryable: 1,
		},
		{
			name: "refusal_keeps_flag", status: "rejected", recoveryPolicy: "abandon",
			failureCode: "APPROVAL_REQUIRED", failureClass: "host_rejection",
			invoked: 0, initialRetryable: 1, wantInvokedValid: true, wantInvoked: 0, wantOwnerStarted: 0, wantRetryable: 1,
		},
		{
			name: "error_with_interrupted_code", status: "error", recoveryPolicy: "abandon",
			failureCode: "TOOL_OWNER_INTERRUPTED", failureClass: "interrupted",
			invoked: 1, initialRetryable: 1, wantInvokedValid: true, wantInvoked: 1, wantOwnerStarted: 1, wantRetryable: 0,
		},
	}

	path := filepath.Join(t.TempDir(), "store.db")
	source := releasedRevision4Store(t, path)
	ord := 1
	insertMsg := func(id, raw string) {
		t.Helper()
		_, err := source.ExecContext(t.Context(), `
			INSERT INTO session_entries(id, session_id, ord, resource_kind, resource_id, created_at)
			VALUES(?, 'fixture-session', ?, 'utterance', ?, '2026-01-01T00:00:05Z')`,
			id, ord, id)
		testutil.FailErr(t, "seed entry "+id, err)
		_, err = source.ExecContext(t.Context(), `
			INSERT INTO messages(id, entry_id, session_id, role, content, tool_result_json, origin, authority, trust_tier, ord, seq, ts)
			VALUES(?, ?, 'fixture-session', 'tool', 'result', ?, 'tool', 'none', 'untrusted', ?, ?, '2026-01-01T00:00:05Z')`,
			id, id, raw, ord, ord)
		testutil.FailErr(t, "seed message "+id, err)
		ord++
	}
	encodeResult := func(receiptID string, c caseSpec) string {
		t.Helper()
		raw, err := json.Marshal(map[string]any{
			"content": "result",
			"tool":    "write",
			"invocation": map[string]any{
				"id":              receiptID,
				"status":          c.status,
				"invoked":         c.invoked == 1,
				"recovery_policy": c.recoveryPolicy,
				"failure": map[string]any{
					"code":      c.failureCode,
					"class":     c.failureClass,
					"retryable": c.initialRetryable == 1,
				},
			},
		})
		testutil.FailErr(t, "marshal tool_result_json "+receiptID, err)
		return string(raw)
	}
	for _, c := range cases {
		receiptID := "rcpt-" + c.name
		_, err := source.ExecContext(t.Context(), `
			INSERT INTO invocation_receipts (
				id, project_id, session_id, tool_call_id, tool_name, contract_digest, args_digest,
				owner, lifecycle, reversibility, evidence_policy, recovery_policy,
				status, invoked, evidence_kind, failure_code, failure_class, failure_retryable,
				failure_owner_ref, started_at, settled_at
			) VALUES (
				?, 'fixture-project', 'fixture-session', ?, 'write', 'cd', 'ad',
				'filesystem', 'effect_attempt', 'reversible', 'attempt', ?,
				?, ?, 'recovery', ?, ?, ?, 'filesystem', '2026-01-01T00:00:01Z', '2026-01-01T00:00:05Z'
			)`, receiptID, "tc-"+c.name, c.recoveryPolicy, c.status, c.invoked, c.failureCode, c.failureClass, c.initialRetryable)
		testutil.FailErr(t, "seed receipt "+c.name, err)
		insertMsg("msg-matched-"+c.name, encodeResult(receiptID, c))
		insertMsg("msg-orphan-"+c.name, encodeResult("gone-"+c.name, c))
	}
	testutil.FailErr(t, "close source", source.Close())

	testutil.FailErr(t, "upgrade released store", UpgradeStaged(t.Context(), path))
	upgraded, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open upgraded store", err)
	defer upgraded.Close()

	q := New(upgraded)
	wantBoolType := func(v int64) string {
		if v == 1 {
			return "true"
		}
		return "false"
	}
	wantInvokedType := func(c caseSpec) string {
		if !c.wantInvokedValid {
			return ""
		}
		if c.wantInvoked == 1 {
			return "true"
		}
		return "false"
	}
	for _, c := range cases {
		row, err := q.GetInvocationReceipt(t.Context(), "rcpt-"+c.name)
		testutil.FailErr(t, "read receipt "+c.name, err)
		if row.OwnerStarted != c.wantOwnerStarted || row.Invoked.Valid != c.wantInvokedValid || (c.wantInvokedValid && row.Invoked.Int64 != c.wantInvoked) || row.FailureRetryable != c.wantRetryable {
			t.Errorf("%s receipt = (owner_started=%d, invoked=%+v, retryable=%d), want (%d, valid=%t/%d, %d)",
				c.name, row.OwnerStarted, row.Invoked, row.FailureRetryable, c.wantOwnerStarted, c.wantInvokedValid, c.wantInvoked, c.wantRetryable)
		}
		for _, prefix := range []string{"msg-matched-", "msg-orphan-"} {
			var invokedType, retryableType string
			testutil.FailErr(t, "read "+prefix+c.name, upgraded.QueryRow(`
				SELECT COALESCE(json_type(tool_result_json, '$.invocation.invoked'), ''),
				       COALESCE(json_type(tool_result_json, '$.invocation.failure.retryable'), '')
				FROM messages WHERE id = ?`, prefix+c.name).Scan(&invokedType, &retryableType))
			if invokedType != wantInvokedType(c) || retryableType != wantBoolType(c.wantRetryable) {
				t.Errorf("%s%s = (invoked=%q, retryable=%q), want (%q, %q)",
					prefix, c.name, invokedType, retryableType, wantInvokedType(c), wantBoolType(c.wantRetryable))
			}
		}
	}
}
