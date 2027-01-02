package verification

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/pkg/api"
)

// Programs that ended while the host was down are told from their own state after a
// restart: never as running, never as passed.
func TestRunsThatEndedUnrecordedAreToldFromTheirPrograms(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "reopen-reconcile.db")
	storeDB := testdbfixture.OpenPath(t, dbPath)

	testdbseed.InsertWorkflowRun(t, storeDB, "run-1", "sess-1", testdbseed.DefaultProjectID)
	store := progresstest.Over(storeDB, progress.NewSQLStore(storeDB))
	bindings := invocation.NewSQLRecorder(storeDB).VerificationBindings()

	mut := progresstest.Edit{Add: []progresstest.Item{{Label: "Full gate", Objective: &progress.ObjectiveSpec{
		Artifact:  progress.VerificationArtifact{Kind: "source_tree", Identity: "root-digest", Version: "rev-1"},
		Predicate: progress.VerificationPredicate{Kind: "suite", Checker: "go test -json ./...", Selector: "pkg", Expected: "pass"},
	}}}}
	added, err := store.Apply(t.Context(), "sess-1", mut, progresstest.Turn{ID: "turn-1"})
	testutil.FailErr(t, "apply objective", err)
	obj := added.Snapshot.Rows[0].Verification.Objective
	declared := added.Snapshot.Rows[0].Verification.DeclaredAt

	// An earlier failure of the check belongs to none of the runs below.
	priorFail := progress.VerificationObservation{
		ReceiptID: "unrelated-earlier-child", CheckID: 1, Objective: obj, Method: "child_exit",
		Selector: "pkg", Observed: "1", Executed: true,
	}
	_, err = store.See(t.Context(), "sess-1", progress.Observed{Artifact: obj.Artifact, Observation: priorFail})
	testutil.FailErr(t, "seed unrelated earlier failure", err)

	// Simulate interrupted writes: three terminal invocation_programs rows
	// (exit 255 failure, exit 0 suite without assertions, pre-spawn rejected)
	// that started for the check, and no recorded end.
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
	testutil.FailErr(t, "seed terminal programs without a recorded end", err)

	testutil.FailErr(t, "record binding for crashed program", bindings.RecordProgramObjective(t.Context(), invocation.ProgramObjectiveBinding{
		ProgramID: "prog-crash", SessionID: "sess-1", RootSessionID: "sess-1",
		ToolCallID: "call-crash", ToolName: "command", RunDisposition: "exact",
		DisplayName: "go test -json ./...", CheckID: 1, Objective: obj, DeclaredAt: declared, AdmittedAt: declared.Add(time.Second),
	}))
	testutil.FailErr(t, "record binding for exit-0 program", bindings.RecordProgramObjective(t.Context(), invocation.ProgramObjectiveBinding{
		ProgramID: "prog-zero", SessionID: "sess-1", RootSessionID: "sess-1",
		ToolCallID: "call-zero", ToolName: "command", RunDisposition: "exact",
		DisplayName: "go test -json ./...", CheckID: 1, Objective: obj, DeclaredAt: declared, AdmittedAt: declared.Add(2 * time.Second),
	}))
	testutil.FailErr(t, "record binding for rejected program", bindings.RecordProgramObjective(t.Context(), invocation.ProgramObjectiveBinding{
		ProgramID: "prog-rej", SessionID: "sess-1", RootSessionID: "sess-1",
		ToolCallID: "call-rej", ToolName: "command", RunDisposition: "exact",
		DisplayName: "go test -json ./...", CheckID: 1, Objective: obj, DeclaredAt: declared, AdmittedAt: declared.Add(3 * time.Second),
	}))

	// Actually CLOSE the SQLite DB handle and open a brand-new handle on the same file.
	testutil.FailErr(t, "close initial db", storeDB.Close())
	reopenedDB := testdbfixture.OpenPath(t, dbPath)

	reopenedBindings := invocation.NewSQLRecorder(reopenedDB).VerificationBindings()

	// Terminal programs must NEVER appear as pending/running after reopen.
	pending, _, err := reopenedBindings.ListCheckRuns(t.Context(), "sess-1")
	testutil.FailErr(t, "list pending on reopen", err)
	if len(pending) != 0 {
		t.Fatalf("terminal programs must never appear as running: %+v", pending)
	}

	_, settlements, err := reopenedBindings.ListCheckRuns(t.Context(), "sess-1")
	testutil.FailErr(t, "list settlements", err)
	if len(settlements) != 3 {
		t.Fatalf("expected 3 settlements, got %d: %+v", len(settlements), settlements)
	}
	var sawCrash, sawZero, sawRej bool
	for _, s := range settlements {
		if s.ProgramID == "prog-crash" &&
			s.ExecutionState == "executed" && s.ObservedVerdict == "failed" && s.ExitCode != nil && *s.ExitCode == 255 && s.ObjectiveDecision == "" {
			sawCrash = true
		}
		// Exit 0 without authoritative suite evaluation MUST NOT invent "passed"
		// and MUST NOT copy the unrelated earlier failure's objective_decision.
		if s.ProgramID == "prog-zero" &&
			s.ExecutionState == "executed" && s.ObservedVerdict == "unverifiable" && s.ExitCode != nil && *s.ExitCode == 0 &&
			s.AssertionSatisfied == nil && s.ObjectiveDecision == "" {
			sawZero = true
		}
		if s.ProgramID == "prog-rej" &&
			s.ExecutionState == "unstarted" && s.ObservedVerdict == "" && s.RefusalCode == "CAPABILITY_REFUSED" && s.ObjectiveDecision == "" {
			sawRej = true
		}
	}
	if !sawCrash || !sawZero || !sawRej {
		t.Fatalf("settlements miss expected states: %+v", settlements)
	}

	// ReadCheckLedger reads the progress snapshot and runs in one transaction.
	snap, ledgerPending, ledgerSettled, err := reopenedBindings.ReadCheckLedger(t.Context(), "sess-1")
	testutil.FailErr(t, "read check ledger", err)
	if len(snap.Rows) != 1 || len(ledgerPending) != 0 || len(ledgerSettled) != 3 {
		t.Fatalf("ledger = rows:%d pending:%d settled:%d, want 1/0/3", len(snap.Rows), len(ledgerPending), len(ledgerSettled))
	}

	svc := New(nil, nil, nil, nil)
	svc.SetSettlementReader(reopenedBindings)
	summary := svc.VerificationSummary(t.Context(), &api.Session{ID: "sess-1"}, nil)
	if summary == nil || summary.RequestedCheck == nil || len(summary.Attempts) != 4 {
		t.Fatalf("summary from atomic ledger = %+v, want requested check and 4 attempts", summary)
	}

	// An unreadable ledger returns nil rather than an empty summary.
	testutil.FailErr(t, "close reopened db", reopenedDB.Close())
	if got := svc.VerificationSummary(t.Context(), &api.Session{ID: "sess-1"}, nil); got != nil {
		t.Fatalf("summary on closed db = %+v, want nil", got)
	}
}
