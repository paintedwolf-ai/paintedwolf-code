package questionrelations_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/questionrelations"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/pkg/api"
)

// A verification run whose program ended without a recorded end appears in both
// tasks and verification_details with the same projected end facts that Den sees.
func TestUnrecordedVerificationEndMatchesTasksAndDetails(t *testing.T) {
	storeDB := openTestDB(t)
	testdbseed.InsertWorkflowRun(t, storeDB, "run-1", "sess-1", testdbseed.DefaultProjectID)
	store := progresstest.Over(storeDB, progress.NewSQLStore(storeDB))
	bindings := invocation.NewSQLRecorder(storeDB).VerificationBindings()

	mut := progresstest.Edit{Add: []progresstest.Item{{Label: "Gate", Objective: &progress.ObjectiveSpec{
		Artifact:  progress.VerificationArtifact{Kind: "source_tree", Identity: "root-digest", Version: "rev-1"},
		Predicate: progress.VerificationPredicate{Kind: "suite", Checker: "go test ./...", Selector: "pkg", Expected: "pass"},
	}}}}
	added, err := store.Apply(t.Context(), "sess-1", mut, progresstest.Turn{ID: "turn-1"})
	testutil.FailErr(t, "apply objective", err)
	obj := added.Snapshot.Rows[0].Verification.Objective
	declared := added.Snapshot.Rows[0].Verification.DeclaredAt
	now := declared.Add(2 * time.Second).UTC().Format(time.RFC3339Nano)
	srcHash := textfile.StringSHA256("go test ./...")

	_, err = storeDB.ExecContext(t.Context(), `
		INSERT INTO session_entries (id, session_id, ord, created_at)
		VALUES ('entry-turn-1', 'sess-1', 1, ?), ('entry-asst-1', 'sess-1', 2, ?)`, now, now)
	testutil.FailErr(t, "seed session entries", err)
	_, err = storeDB.ExecContext(t.Context(), `
		INSERT INTO messages (id, entry_id, session_id, role, origin, authority, trust_tier, kind, content, seq, ord, ts)
		VALUES ('turn-1', 'entry-turn-1', 'sess-1', 'user', 'user', 'user', 'trusted', 'message', 'run', 1, 1, ?),
		       ('asst-1', 'entry-asst-1', 'sess-1', 'assistant', 'model', 'none', 'untrusted', 'message', 'running', 2, 2, ?)`, now, now)
	testutil.FailErr(t, "seed messages", err)
	_, err = storeDB.ExecContext(t.Context(), `
		INSERT INTO invocation_receipts (id, project_id, session_id, assistant_message_id, tool_call_id, tool_name, contract_digest, args_digest, owner, lifecycle, reversibility, evidence_policy, recovery_policy, status, invoked, started_at)
		VALUES ('rec-exit', ?, 'sess-1', 'asst-1', 'call-exit', 'command', 'cd', 'ad', 'processes', 'durable_job', 'recoverable', 'job', 'owner', 'completed', 1, ?),
		       ('rec-rej', ?, 'sess-1', 'asst-1', 'call-rej', 'command', 'cd', 'ad', 'processes', 'durable_job', 'recoverable', 'job', 'owner', 'completed', 1, ?)`,
		testdbseed.DefaultProjectID, now, testdbseed.DefaultProjectID, now)
	testutil.FailErr(t, "seed receipts", err)
	_, err = storeDB.ExecContext(t.Context(), `
		INSERT INTO invocation_programs (id, parent_receipt_id, root_execution_id, language_version, catalog_digest, source_unit_id, source_digest, source_ref, source_exact, plan_ref, syntax_validated, state, status_code, stop_code, detail_ref, started_at, settled_at)
		VALUES ('prog-exit', 'rec-exit', 'root-exit', 1, 'cat', 'submitted', ?, 'output:exit', 1, 'output:exit', 1, 'completed', 2, '', 'output:prog-exit:stdout', ?, ?),
		       ('prog-rej', 'rec-rej', 'root-rej', 1, 'cat', 'submitted', ?, 'output:rej', 1, 'output:rej', 1, 'rejected', NULL, 'CAPABILITY_REFUSED', '', ?, ?)`,
		srcHash, now, now, srcHash, now, now)
	testutil.FailErr(t, "seed terminal programs", err)
	_, err = storeDB.ExecContext(t.Context(), `
		INSERT INTO invocation_program_sources (program_id, source_unit_id, source_id, revision, representation, sha256, start_byte, end_byte, detail_ref)
		VALUES ('prog-exit', 'submitted', 'inline', '1', 'utf8-no-bom', ?, 0, 12, 'output:exit')`, srcHash)
	testutil.FailErr(t, "seed program source", err)
	_, err = storeDB.ExecContext(t.Context(), `
		INSERT INTO invocation_program_nodes (program_id, node_id, source_unit_id, start_byte, end_byte, line, column_number, state)
		VALUES ('prog-exit', 'node-1', 'submitted', 0, 12, 1, 1, 'reached')`)
	testutil.FailErr(t, "seed program node", err)
	_, err = storeDB.ExecContext(t.Context(), `
		INSERT INTO invocation_program_definitions (program_id, definition_digest, operation_id, owner, lifecycle, definition_json)
		VALUES ('prog-exit', 'def', 'op:command', 'processes', 'durable_job', '{}')`)
	testutil.FailErr(t, "seed program definition", err)
	_, err = storeDB.ExecContext(t.Context(), `
		INSERT INTO invocation_program_executions (
			id, program_id, node_id, ordinal, parent_execution_id, actor_id, scope_json,
			operation_id, definition_digest, arguments_representation, arguments_digest,
			arguments_ref, canonical, state, owner, lifecycle, owner_invoked, status_code, started_at, settled_at
		) VALUES (
			'child-exit-1', 'prog-exit', 'node-1', 1, 'root-exit', 'actor-1', '{}',
			'op:command', 'def', 'operation_arguments_v1', 'argd',
			'output:args', 'go test', 'completed', 'processes', 'durable_job', 1, 2, ?, ?
		)`, now, now)
	testutil.FailErr(t, "seed child execution", err)

	testutil.FailErr(t, "record exit binding", bindings.RecordProgramObjective(t.Context(), invocation.ProgramObjectiveBinding{
		ProgramID: "prog-exit", SessionID: "sess-1", RootSessionID: "sess-1",
		ToolCallID: "call-exit", ToolName: "command", RunDisposition: "exact",
		DisplayName: "go test ./...", CheckID: 1, Objective: obj, DeclaredAt: declared, AdmittedAt: declared.Add(time.Second),
	}))
	testutil.FailErr(t, "record rejected binding", bindings.RecordProgramObjective(t.Context(), invocation.ProgramObjectiveBinding{
		ProgramID: "prog-rej", SessionID: "sess-1", RootSessionID: "sess-1",
		ToolCallID: "call-rej", ToolName: "command", RunDisposition: "exact",
		DisplayName: "go test ./...", CheckID: 1, Objective: obj, DeclaredAt: declared, AdmittedAt: declared.Add(2 * time.Second),
	}))

	_, settlements, err := bindings.ListCheckRuns(t.Context(), "sess-1")
	testutil.FailErr(t, "list settlements", err)
	byProg := map[string]invocation.VerificationSettlement{}
	for _, s := range settlements {
		byProg[s.ProgramID] = s
	}

	var tasks []recordrelations.TasksRow
	var details []recordrelations.VerificationDetailsRow
	testutil.FailErr(t, "read tasks and details", db.InTx(t.Context(), storeDB, nil, nil, func(_ *db.Queries, tx *sql.Tx) error {
		rc := questionrelations.ReaderContext{
			Tx:     tx,
			Reach:  recordrelations.Reach{Topology: recordrelations.Topology{SessionID: "sess-1"}},
			Guards: settledGuards(),
		}
		var readErr error
		if tasks, _, readErr = questionrelations.ReadTasks(t.Context(), rc, recordrelations.Request{}); readErr != nil {
			return readErr
		}
		details, readErr = questionrelations.ReadVerificationDetails(t.Context(), rc, recordrelations.Request{})
		return readErr
	}))

	taskByID := map[string]recordrelations.TasksRow{}
	for _, row := range tasks {
		taskByID[row.Id] = row
	}
	detailByID := map[string]recordrelations.VerificationDetailsRow{}
	for _, row := range details {
		detailByID[row.Id] = row
	}

	for _, progID := range []string{"prog-exit", "prog-rej"} {
		want := byProg[progID]
		taskID := progress.RunVerificationID(progID)
		task, ok := taskByID[taskID]
		if !ok || task.State != string(questionledgers.TaskDone) {
			t.Fatalf("%s: task = %+v (ok=%v), want done", progID, task, ok)
		}
		got, ok := detailByID[taskID]
		if !ok {
			t.Fatalf("%s: missing from verification_details (have %+v)", progID, detailByID)
		}
		wantExecuted := want.ExecutionState == api.VerificationExecutionStateExecuted
		if got.Executed == nil || (*got.Executed == 1) != wantExecuted {
			t.Errorf("%s: executed = %v, want %v", progID, got.Executed, wantExecuted)
		}
		if (want.ExitCode == nil) != (got.ExitStatus == nil) || (want.ExitCode != nil && *got.ExitStatus != int64(*want.ExitCode)) {
			t.Errorf("%s: exit_status = %v, want %v", progID, got.ExitStatus, want.ExitCode)
		}
		gotRefusal := ""
		if got.RefusalCode != nil {
			gotRefusal = *got.RefusalCode
		}
		if gotRefusal != want.RefusalCode {
			t.Errorf("%s: refusal_code = %q, want %q", progID, gotRefusal, want.RefusalCode)
		}
		gotReceipt := ""
		if got.ReceiptId != nil {
			gotReceipt = *got.ReceiptId
		}
		if gotReceipt != want.ChildReceiptID {
			t.Errorf("%s: receipt_id = %q, want %q", progID, gotReceipt, want.ChildReceiptID)
		}
	}
}
