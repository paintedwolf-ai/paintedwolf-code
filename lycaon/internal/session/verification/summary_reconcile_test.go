package verification

import (
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
)

func TestReconcileTerminalObjectivesConvergesOnReopen(t *testing.T) {
	db := testdbfixture.Open(t, "reconcile-terminal.db")
	testdbseed.InsertWorkflowRun(t, db, "run-1", "sess-1", testdbseed.DefaultProjectID)
	store := progress.NewSQLStore(db)
	recorder := invocation.NewSQLRecorder(db)

	mut, err := progress.PrepareMutation(map[string]any{
		"add": []any{map[string]any{"label": "Full gate"}},
		"objective": map[string]any{
			"artifact":  map[string]any{"kind": "source_tree", "identity": "root-digest", "version": "rev-1"},
			"predicate": map[string]any{"kind": "exit_status", "checker": "tox -e full", "selector": "full", "expected": "0"},
		},
	})
	testutil.FailErr(t, "prepare objective", err)
	added, err := store.Apply(t.Context(), "sess-1", mut, progress.ApplyOptions{TurnID: "turn-1"})
	testutil.FailErr(t, "apply objective", err)
	obj := added.Snapshot.Rows[0].Verification.Objective
	declared := added.Snapshot.Rows[0].Verification.DeclaredAt

	// Simulate an interrupted write: invocation_programs reached terminal state
	// (completed with exit 255) and invocation_program_objectives exists,
	// but verification_settlements has NO row!
	now := declared.Add(2 * time.Second).UTC().Format(time.RFC3339Nano)
	srcHash := textfile.StringSHA256("tox -e full")
	_, err = db.ExecContext(t.Context(), `
		INSERT INTO session_entries (id, session_id, ord, created_at)
		VALUES ('entry-turn-1', 'sess-1', 1, ?),
		       ('entry-asst-1', 'sess-1', 2, ?)`, now, now)
	testutil.FailErr(t, "seed session entries", err)
	_, err = db.ExecContext(t.Context(), `
		INSERT INTO messages (id, entry_id, session_id, role, origin, authority, trust_tier, kind, content, seq, ord, ts)
		VALUES ('turn-1', 'entry-turn-1', 'sess-1', 'user', 'user', 'user', 'trusted', 'message', 'run', 1, 1, ?),
		       ('asst-1', 'entry-asst-1', 'sess-1', 'assistant', 'model', 'none', 'untrusted', 'message', 'running', 2, 2, ?)`, now, now)
	testutil.FailErr(t, "seed messages", err)
	_, err = db.ExecContext(t.Context(), `
		INSERT INTO invocation_receipts (id, project_id, session_id, assistant_message_id, tool_call_id, tool_name, contract_digest, args_digest, owner, lifecycle, reversibility, evidence_policy, recovery_policy, status, invoked, started_at)
		VALUES ('rec-crash', ?, 'sess-1', 'asst-1', 'call-crash', 'command', 'cd', 'ad', 'processes', 'durable_job', 'recoverable', 'job', 'owner', 'completed', 1, ?),
		       ('rec-rej', ?, 'sess-1', 'asst-1', 'call-rej', 'command', 'cd', 'ad', 'processes', 'durable_job', 'recoverable', 'job', 'owner', 'completed', 1, ?)`,
		testdbseed.DefaultProjectID, now, testdbseed.DefaultProjectID, now)
	testutil.FailErr(t, "seed receipts", err)
	_, err = db.ExecContext(t.Context(), `
		INSERT INTO invocation_programs (id, parent_receipt_id, root_execution_id, language_version, catalog_digest, source_unit_id, source_digest, source_ref, source_exact, plan_ref, syntax_validated, state, status_code, stop_code, detail_ref, started_at, settled_at)
		VALUES ('prog-crash', 'rec-crash', 'root-crash', 1, 'cat', 'submitted', ?, 'output:crash', 1, 'output:crash', 1, 'completed', 255, '', 'output:prog-crash:stdout', ?, ?),
		       ('prog-rej', 'rec-rej', 'root-rej', 1, 'cat', 'submitted', ?, 'output:rej', 1, 'output:rej', 1, 'rejected', NULL, 'CAPABILITY_REFUSED', '', ?, ?)`,
		srcHash, now, now, srcHash, now, now)
	testutil.FailErr(t, "seed terminal programs without settlements", err)

	testutil.FailErr(t, "record binding for crashed program", recorder.RecordProgramObjective(t.Context(), invocation.ProgramObjectiveBinding{
		ProgramID: "prog-crash", SessionID: "sess-1", RootSessionID: "sess-1",
		ToolCallID: "call-crash", ToolName: "command", RunDisposition: "exact",
		DisplayName: "tox -e full", Objective: obj, DeclaredAt: declared, AdmittedAt: declared.Add(time.Second),
	}))
	testutil.FailErr(t, "record binding for rejected program", recorder.RecordProgramObjective(t.Context(), invocation.ProgramObjectiveBinding{
		ProgramID: "prog-rej", SessionID: "sess-1", RootSessionID: "sess-1",
		ToolCallID: "call-rej", ToolName: "command", RunDisposition: "exact",
		DisplayName: "tox -e full", Objective: obj, DeclaredAt: declared, AdmittedAt: declared.Add(3 * time.Second),
	}))

	// Reopen stores: terminal programs must NEVER appear as pending/running!
	reopenedRecorder := invocation.NewSQLRecorder(db)
	reopenedProgress := progress.NewSQLStore(db)
	pending, err := reopenedRecorder.ListPendingProgramObjectives(t.Context(), "sess-1")
	testutil.FailErr(t, "list pending on reopen", err)
	if len(pending) != 0 {
		t.Fatalf("terminal programs must never appear as running: %+v", pending)
	}

	// Reconcile converges durably without re-execution, and is idempotent on replay.
	testutil.FailErr(t, "reconcile terminal objectives", ReconcileTerminalObjectives(t.Context(), "sess-1", reopenedRecorder, reopenedProgress))
	testutil.FailErr(t, "idempotent second reconcile", ReconcileTerminalObjectives(t.Context(), "sess-1", reopenedRecorder, reopenedProgress))

	settlements, err := reopenedRecorder.ListVerificationSettlements(t.Context(), "sess-1")
	testutil.FailErr(t, "list reconciled settlements", err)
	if len(settlements) != 2 {
		t.Fatalf("expected 2 reconciled settlements, got %d: %+v", len(settlements), settlements)
	}
	var sawCrash, sawRej bool
	for _, s := range settlements {
		if s.ProgramID == "prog-crash" && s.ExecutionState == "executed" && s.ObservedVerdict == "failed" && s.ExitCode != nil && *s.ExitCode == 255 {
			sawCrash = true
		}
		if s.ProgramID == "prog-rej" && s.ExecutionState == "unstarted" && s.ObservedVerdict == "" && s.RefusalCode == "CAPABILITY_REFUSED" {
			sawRej = true
		}
	}
	if !sawCrash || !sawRej {
		t.Fatalf("reconciled settlements missing expected states: %+v", settlements)
	}
}
