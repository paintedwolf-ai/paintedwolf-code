package verification

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
)

func TestReconcileTerminalObjectivesTrueDBCloseAndReopen(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "reopen-reconcile.db")
	storeDB := testdbfixture.OpenPath(t, dbPath)

	testdbseed.InsertWorkflowRun(t, storeDB, "run-1", "sess-1", testdbseed.DefaultProjectID)
	store := progress.NewSQLStore(storeDB)
	bindings := invocation.NewSQLRecorder(storeDB).VerificationBindings()

	mut, err := progress.PrepareMutation(map[string]any{
		"add": []any{map[string]any{"label": "Full gate"}},
		"objective": map[string]any{
			"artifact":  map[string]any{"kind": "source_tree", "identity": "root-digest", "version": "rev-1"},
			"predicate": map[string]any{"kind": "suite", "checker": "go test -json ./...", "selector": "pkg", "expected": "pass"},
		},
	})
	testutil.FailErr(t, "prepare objective", err)
	added, err := store.Apply(t.Context(), "sess-1", mut, progress.ApplyOptions{TurnID: "turn-1"})
	testutil.FailErr(t, "apply objective", err)
	obj := added.Snapshot.Rows[0].Verification.Objective
	declared := added.Snapshot.Rows[0].Verification.DeclaredAt

	// Seed an unrelated earlier failed decision on the objective to verify
	// reconciliation NEVER copies an unrelated attempt's objective_decision.
	priorFail := progress.VerificationObservation{
		ReceiptID: "unrelated-earlier-child", Objective: obj, Method: "child_exit",
		Selector: "pkg", Observed: "1", Executed: true,
	}
	_, err = store.Apply(t.Context(), "sess-1", progress.Mutation{}, progress.ApplyOptions{
		CurrentArtifact: obj.Artifact, Observation: &priorFail,
	})
	testutil.FailErr(t, "seed unrelated earlier failure", err)

	// Simulate interrupted writes: three terminal invocation_programs rows
	// (exit 255 failure, exit 0 suite without assertions, pre-spawn rejected)
	// with bindings, and ZERO verification_settlements rows.
	now := declared.Add(2 * time.Second).UTC().Format(time.RFC3339Nano)
	srcHash := textfile.StringSHA256("go test -json ./...")
	_, err = storeDB.ExecContext(t.Context(), `
		INSERT INTO session_entries (id, session_id, ord, created_at)
		VALUES ('entry-turn-1', 'sess-1', 1, ?),
		       ('entry-asst-1', 'sess-1', 2, ?)`, now, now)
	testutil.FailErr(t, "seed session entries", err)
	_, err = storeDB.ExecContext(t.Context(), `
		INSERT INTO messages (id, entry_id, session_id, role, origin, authority, trust_tier, kind, content, seq, ord, ts)
		VALUES ('turn-1', 'entry-turn-1', 'sess-1', 'user', 'user', 'user', 'trusted', 'message', 'run', 1, 1, ?),
		       ('asst-1', 'entry-asst-1', 'sess-1', 'assistant', 'model', 'none', 'untrusted', 'message', 'running', 2, 2, ?)`, now, now)
	testutil.FailErr(t, "seed messages", err)
	_, err = storeDB.ExecContext(t.Context(), `
		INSERT INTO invocation_receipts (id, project_id, session_id, assistant_message_id, tool_call_id, tool_name, contract_digest, args_digest, owner, lifecycle, reversibility, evidence_policy, recovery_policy, status, invoked, started_at)
		VALUES ('rec-crash', ?, 'sess-1', 'asst-1', 'call-crash', 'command', 'cd', 'ad', 'processes', 'durable_job', 'recoverable', 'job', 'owner', 'completed', 1, ?),
		       ('rec-zero', ?, 'sess-1', 'asst-1', 'call-zero', 'command', 'cd', 'ad', 'processes', 'durable_job', 'recoverable', 'job', 'owner', 'completed', 1, ?),
		       ('rec-rej', ?, 'sess-1', 'asst-1', 'call-rej', 'command', 'cd', 'ad', 'processes', 'durable_job', 'recoverable', 'job', 'owner', 'completed', 1, ?)`,
		testdbseed.DefaultProjectID, now, testdbseed.DefaultProjectID, now, testdbseed.DefaultProjectID, now)
	testutil.FailErr(t, "seed receipts", err)
	_, err = storeDB.ExecContext(t.Context(), `
		INSERT INTO invocation_programs (id, parent_receipt_id, root_execution_id, language_version, catalog_digest, source_unit_id, source_digest, source_ref, source_exact, plan_ref, syntax_validated, state, status_code, stop_code, detail_ref, started_at, settled_at)
		VALUES ('prog-crash', 'rec-crash', 'root-crash', 1, 'cat', 'submitted', ?, 'output:crash', 1, 'output:crash', 1, 'completed', 255, '', 'output:prog-crash:stdout', ?, ?),
		       ('prog-zero', 'rec-zero', 'root-zero', 1, 'cat', 'submitted', ?, 'output:zero', 1, 'output:zero', 1, 'completed', 0, '', 'output:prog-zero:stdout', ?, ?),
		       ('prog-rej', 'rec-rej', 'root-rej', 1, 'cat', 'submitted', ?, 'output:rej', 1, 'output:rej', 1, 'rejected', NULL, 'CAPABILITY_REFUSED', '', ?, ?)`,
		srcHash, now, now, srcHash, now, now, srcHash, now, now)
	testutil.FailErr(t, "seed terminal programs without settlements", err)

	testutil.FailErr(t, "record binding for crashed program", bindings.RecordProgramObjective(t.Context(), invocation.ProgramObjectiveBinding{
		ProgramID: "prog-crash", SessionID: "sess-1", RootSessionID: "sess-1",
		ToolCallID: "call-crash", ToolName: "command", RunDisposition: "exact",
		DisplayName: "go test -json ./...", Objective: obj, DeclaredAt: declared, AdmittedAt: declared.Add(time.Second),
	}))
	testutil.FailErr(t, "record binding for exit-0 program", bindings.RecordProgramObjective(t.Context(), invocation.ProgramObjectiveBinding{
		ProgramID: "prog-zero", SessionID: "sess-1", RootSessionID: "sess-1",
		ToolCallID: "call-zero", ToolName: "command", RunDisposition: "exact",
		DisplayName: "go test -json ./...", Objective: obj, DeclaredAt: declared, AdmittedAt: declared.Add(2 * time.Second),
	}))
	testutil.FailErr(t, "record binding for rejected program", bindings.RecordProgramObjective(t.Context(), invocation.ProgramObjectiveBinding{
		ProgramID: "prog-rej", SessionID: "sess-1", RootSessionID: "sess-1",
		ToolCallID: "call-rej", ToolName: "command", RunDisposition: "exact",
		DisplayName: "go test -json ./...", Objective: obj, DeclaredAt: declared, AdmittedAt: declared.Add(3 * time.Second),
	}))

	// Actually CLOSE the SQLite DB handle and open a brand-new handle on the same file.
	testutil.FailErr(t, "close initial db", storeDB.Close())
	reopenedDB := testdbfixture.OpenPath(t, dbPath)

	reopenedBindings := invocation.NewSQLRecorder(reopenedDB).VerificationBindings()
	reopenedProgress := progress.NewSQLStore(reopenedDB)

	// Terminal programs must NEVER appear as pending/running after reopen.
	pending, err := reopenedBindings.ListPendingProgramObjectives(t.Context(), "sess-1")
	testutil.FailErr(t, "list pending on reopen", err)
	if len(pending) != 0 {
		t.Fatalf("terminal programs must never appear as running: %+v", pending)
	}

	// Reconcile converges durably without re-execution, and is idempotent on replay.
	testutil.FailErr(t, "reconcile terminal objectives", ReconcileTerminalObjectives(t.Context(), "sess-1", reopenedBindings, reopenedProgress))
	testutil.FailErr(t, "idempotent second reconcile", ReconcileTerminalObjectives(t.Context(), "sess-1", reopenedBindings, reopenedProgress))

	settlements, err := reopenedBindings.ListVerificationSettlements(t.Context(), "sess-1")
	testutil.FailErr(t, "list reconciled settlements", err)
	if len(settlements) != 3 {
		t.Fatalf("expected 3 reconciled settlements, got %d: %+v", len(settlements), settlements)
	}
	var sawCrash, sawZero, sawRej bool
	for _, s := range settlements {
		if s.ProgramID == "prog-crash" && s.TerminalOccurrenceID == "reconciled:prog-crash" &&
			s.ExecutionState == "executed" && s.ObservedVerdict == "failed" && s.ExitCode != nil && *s.ExitCode == 255 && s.ObjectiveDecision == "" {
			sawCrash = true
		}
		// Exit 0 without authoritative suite evaluation MUST NOT invent "passed"
		// and MUST NOT copy the unrelated earlier failure's objective_decision.
		if s.ProgramID == "prog-zero" && s.TerminalOccurrenceID == "reconciled:prog-zero" &&
			s.ExecutionState == "executed" && s.ObservedVerdict == "unverifiable" && s.ExitCode != nil && *s.ExitCode == 0 &&
			s.AssertionSatisfied == nil && s.ObjectiveDecision == "" {
			sawZero = true
		}
		if s.ProgramID == "prog-rej" && s.TerminalOccurrenceID == "reconciled:prog-rej" &&
			s.ExecutionState == "unstarted" && s.ObservedVerdict == "" && s.RefusalCode == "CAPABILITY_REFUSED" &&
			s.ObjectiveDecision == "" {
			sawRej = true
		}
	}
	if !sawCrash || !sawZero || !sawRej {
		t.Fatalf("reconciled settlements missing expected states: %+v", settlements)
	}
	// Item's own headline, prior decision, and history remain intact after reopen + reconcile.
	snap, err := reopenedProgress.Snapshot(t.Context(), "sess-1")
	testutil.FailErr(t, "load snapshot after reconcile", err)
	if len(snap.Rows) != 1 || snap.Rows[0].Label != "Full gate" {
		t.Fatalf("item headline changed after reconcile: %+v", snap.Rows)
	}
	v := snap.Rows[0].Verification
	if v == nil || v.Decision.ReceiptID != "unrelated-earlier-child" || v.Decision.Status != "failed" {
		t.Fatalf("reopened prior decision = %+v, want unrelated-earlier-child failed preserved", v)
	}
	if len(v.History) < 1 || v.History[0].Observation.ReceiptID != "unrelated-earlier-child" {
		t.Fatalf("reopened verification history = %+v, want prior attempt preserved", v.History)
	}
}

func TestReconcileTerminalObjectivesContinuesPastMissingProgressItem(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "missing-item-reconcile.db")
	storeDB := testdbfixture.OpenPath(t, dbPath)

	testdbseed.InsertWorkflowRun(t, storeDB, "run-1", "sess-1", testdbseed.DefaultProjectID)
	store := progress.NewSQLStore(storeDB)
	bindings := invocation.NewSQLRecorder(storeDB).VerificationBindings()

	mut, err := progress.PrepareMutation(map[string]any{
		"add": []any{map[string]any{"label": "Surviving gate"}},
		"objective": map[string]any{
			"artifact":  map[string]any{"kind": "source_tree", "identity": "root-digest", "version": "rev-1"},
			"predicate": map[string]any{"kind": "suite", "checker": "go test ./...", "selector": "pkg", "expected": "pass"},
		},
	})
	testutil.FailErr(t, "prepare objective", err)
	added, err := store.Apply(t.Context(), "sess-1", mut, progress.ApplyOptions{TurnID: "turn-1"})
	testutil.FailErr(t, "apply objective", err)
	survivingObj := added.Snapshot.Rows[0].Verification.Objective
	missingObj := survivingObj
	missingObj.ItemID = "deleted-item-id"
	declared := added.Snapshot.Rows[0].Verification.DeclaredAt

	now := declared.Add(2 * time.Second).UTC().Format(time.RFC3339Nano)
	srcHash := textfile.StringSHA256("go test ./...")
	_, err = storeDB.ExecContext(t.Context(), `
		INSERT INTO session_entries (id, session_id, ord, created_at)
		VALUES ('entry-turn-1', 'sess-1', 1, ?),
		       ('entry-asst-1', 'sess-1', 2, ?)`, now, now)
	testutil.FailErr(t, "seed session entries", err)
	_, err = storeDB.ExecContext(t.Context(), `
		INSERT INTO messages (id, entry_id, session_id, role, origin, authority, trust_tier, kind, content, seq, ord, ts)
		VALUES ('turn-1', 'entry-turn-1', 'sess-1', 'user', 'user', 'user', 'trusted', 'message', 'run', 1, 1, ?),
		       ('asst-1', 'entry-asst-1', 'sess-1', 'assistant', 'model', 'none', 'untrusted', 'message', 'running', 2, 2, ?)`, now, now)
	testutil.FailErr(t, "seed messages", err)
	_, err = storeDB.ExecContext(t.Context(), `
		INSERT INTO invocation_receipts (id, project_id, session_id, assistant_message_id, tool_call_id, tool_name, contract_digest, args_digest, owner, lifecycle, reversibility, evidence_policy, recovery_policy, status, invoked, started_at)
		VALUES ('rec-missing', ?, 'sess-1', 'asst-1', 'call-missing', 'command', 'cd', 'ad', 'processes', 'durable_job', 'recoverable', 'job', 'owner', 'completed', 1, ?),
		       ('rec-ok', ?, 'sess-1', 'asst-1', 'call-ok', 'command', 'cd', 'ad', 'processes', 'durable_job', 'recoverable', 'job', 'owner', 'completed', 1, ?)`,
		testdbseed.DefaultProjectID, now, testdbseed.DefaultProjectID, now)
	testutil.FailErr(t, "seed receipts", err)
	_, err = storeDB.ExecContext(t.Context(), `
		INSERT INTO invocation_programs (id, parent_receipt_id, root_execution_id, language_version, catalog_digest, source_unit_id, source_digest, source_ref, source_exact, plan_ref, syntax_validated, state, status_code, stop_code, detail_ref, started_at, settled_at)
		VALUES ('prog-missing', 'rec-missing', 'root-missing', 1, 'cat', 'submitted', ?, 'output:missing', 1, 'output:missing', 1, 'rejected', NULL, 'CAPABILITY_REFUSED', '', ?, ?),
		       ('prog-ok', 'rec-ok', 'root-ok', 1, 'cat', 'submitted', ?, 'output:ok', 1, 'output:ok', 1, 'failed', 1, '', '', ?, ?)`,
		srcHash, now, now, srcHash, now, now)
	testutil.FailErr(t, "seed programs", err)

	testutil.FailErr(t, "bind missing", bindings.RecordProgramObjective(t.Context(), invocation.ProgramObjectiveBinding{
		ProgramID: "prog-missing", SessionID: "sess-1", RootSessionID: "sess-1",
		ToolCallID: "call-missing", ToolName: "command", RunDisposition: "exact",
		DisplayName: "missing item gate", Objective: missingObj, DeclaredAt: declared, AdmittedAt: declared.Add(time.Second),
	}))
	testutil.FailErr(t, "bind surviving", bindings.RecordProgramObjective(t.Context(), invocation.ProgramObjectiveBinding{
		ProgramID: "prog-ok", SessionID: "sess-1", RootSessionID: "sess-1",
		ToolCallID: "call-ok", ToolName: "command", RunDisposition: "exact",
		DisplayName: "surviving gate", Objective: survivingObj, DeclaredAt: declared, AdmittedAt: declared.Add(2 * time.Second),
	}))

	testutil.FailErr(t, "ReconcileTerminalObjectives", ReconcileTerminalObjectives(t.Context(), "sess-1", bindings, store))
	settlements, err := bindings.ListVerificationSettlements(t.Context(), "sess-1")
	testutil.FailErr(t, "ListVerificationSettlements", err)
	var sawMissing, sawOK bool
	for _, s := range settlements {
		if s.ProgramID == "prog-missing" && s.ExecutionState == "unstarted" && s.RefusalCode == "CAPABILITY_REFUSED" {
			sawMissing = true
		}
		if s.ProgramID == "prog-ok" && s.ObservedVerdict == "failed" {
			sawOK = true
		}
	}
	if !sawMissing || !sawOK {
		t.Fatalf("settlements = %+v, want both prog-missing and prog-ok reconciled", settlements)
	}
}

type failingProgressApplier struct {
	progress.Store
	err error
}

func (f failingProgressApplier) Apply(context.Context, string, progress.Mutation, progress.ApplyOptions) (progress.MutationResult, error) {
	return progress.MutationResult{}, f.err
}

func TestReconcileTerminalObjectivesStopsBeforeSettlingWhenApplyFails(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "apply-fail-reconcile.db")
	storeDB := testdbfixture.OpenPath(t, dbPath)

	testdbseed.InsertWorkflowRun(t, storeDB, "run-1", "sess-1", testdbseed.DefaultProjectID)
	store := progress.NewSQLStore(storeDB)
	bindings := invocation.NewSQLRecorder(storeDB).VerificationBindings()

	mut, err := progress.PrepareMutation(map[string]any{
		"add": []any{map[string]any{"label": "Keep this headline"}},
		"objective": map[string]any{
			"artifact":  map[string]any{"kind": "source_tree", "identity": "root-digest", "version": "rev-1"},
			"predicate": map[string]any{"kind": "suite", "checker": "go test -json ./...", "selector": "pkg", "expected": "pass"},
		},
	})
	testutil.FailErr(t, "prepare objective", err)
	added, err := store.Apply(t.Context(), "sess-1", mut, progress.ApplyOptions{TurnID: "turn-1"})
	testutil.FailErr(t, "apply objective", err)
	obj := added.Snapshot.Rows[0].Verification.Objective
	declared := added.Snapshot.Rows[0].Verification.DeclaredAt

	now := declared.Add(2 * time.Second).UTC().Format(time.RFC3339Nano)
	srcHash := textfile.StringSHA256("go test -json ./...")
	_, err = storeDB.ExecContext(t.Context(), `
		INSERT INTO session_entries (id, session_id, ord, created_at)
		VALUES ('entry-turn-1', 'sess-1', 1, ?),
		       ('entry-asst-1', 'sess-1', 2, ?)`, now, now)
	testutil.FailErr(t, "seed session entries", err)
	_, err = storeDB.ExecContext(t.Context(), `
		INSERT INTO messages (id, entry_id, session_id, role, origin, authority, trust_tier, kind, content, seq, ord, ts)
		VALUES ('turn-1', 'entry-turn-1', 'sess-1', 'user', 'user', 'user', 'trusted', 'message', 'run', 1, 1, ?),
		       ('asst-1', 'entry-asst-1', 'sess-1', 'assistant', 'model', 'none', 'untrusted', 'message', 'running', 2, 2, ?)`, now, now)
	testutil.FailErr(t, "seed messages", err)
	_, err = storeDB.ExecContext(t.Context(), `
		INSERT INTO invocation_receipts (id, project_id, session_id, assistant_message_id, tool_call_id, tool_name, contract_digest, args_digest, owner, lifecycle, reversibility, evidence_policy, recovery_policy, status, invoked, started_at)
		VALUES ('rec-rej', ?, 'sess-1', 'asst-1', 'call-rej', 'command', 'cd', 'ad', 'processes', 'durable_job', 'recoverable', 'job', 'owner', 'completed', 1, ?)`,
		testdbseed.DefaultProjectID, now)
	testutil.FailErr(t, "seed receipt", err)
	_, err = storeDB.ExecContext(t.Context(), `
		INSERT INTO invocation_programs (id, parent_receipt_id, root_execution_id, language_version, catalog_digest, source_unit_id, source_digest, source_ref, source_exact, plan_ref, syntax_validated, state, status_code, stop_code, detail_ref, started_at, settled_at)
		VALUES ('prog-rej', 'rec-rej', 'root-rej', 1, 'cat', 'submitted', ?, 'output:rej', 1, 'output:rej', 1, 'rejected', NULL, 'CAPABILITY_REFUSED', '', ?, ?)`,
		srcHash, now, now)
	testutil.FailErr(t, "seed rejected program", err)
	testutil.FailErr(t, "record binding", bindings.RecordProgramObjective(t.Context(), invocation.ProgramObjectiveBinding{
		ProgramID: "prog-rej", SessionID: "sess-1", RootSessionID: "sess-1",
		ToolCallID: "call-rej", ToolName: "command", RunDisposition: "exact",
		DisplayName: "go test -json ./...", Objective: obj, DeclaredAt: declared, AdmittedAt: declared.Add(time.Second),
	}))

	applyErr := errors.New("progress apply unavailable")
	err = ReconcileTerminalObjectives(t.Context(), "sess-1", bindings, failingProgressApplier{Store: store, err: applyErr})
	if !errors.Is(err, applyErr) {
		t.Fatalf("ReconcileTerminalObjectives err = %v, want %v", err, applyErr)
	}
	settlements, err := bindings.ListVerificationSettlements(t.Context(), "sess-1")
	testutil.FailErr(t, "list settlements after apply failure", err)
	if len(settlements) != 0 {
		t.Fatalf("expected 0 settlements when Apply fails, got %+v", settlements)
	}
}
