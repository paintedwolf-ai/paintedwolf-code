package invocation_test

import (
	"database/sql"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSQLRecorderRejectsNilDatabase(t *testing.T) {
	recorder := invocation.NewSQLRecorder(nil)
	if _, err := recorder.Begin(t.Context(), invocation.Start{}); err == nil {
		t.Fatal("nil database recorder accepted a receipt")
	}
}

func TestSQLRecorderSettlesContractReceipt(t *testing.T) {
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "session-1", testdbseed.DefaultProjectID)
	contract, ok := toolcontract.Lookup("task")
	if !ok {
		t.Fatal("task contract is not declared")
	}
	recorder := invocation.NewSQLRecorder(database)
	receipt, err := recorder.Begin(t.Context(), invocation.Start{
		ProjectID: testdbseed.DefaultProjectID, SessionID: "session-1",
		ToolCallID: "call-1", ToolName: "task",
		Args: map[string]any{
			"agent_type": "implementer",
			"brief": map[string]any{
				"goal":      "build",
				"done_when": []string{"Return results."},
			},
		}, Contract: contract,
	})
	testutil.FailErr(t, "begin receipt", err)
	if receipt.Status != api.InvocationStatusRunning || receipt.Owner != "workers" {
		t.Fatalf("running receipt = %+v", receipt)
	}
	running, err := recorder.ListSession(t.Context(), "session-1")
	testutil.FailErr(t, "list running receipt", err)
	if len(running) != 1 || running[0].Evidence.Kind != "pending" {
		t.Fatalf("running receipts = %+v", running)
	}
	settled, err := recorder.Settle(t.Context(), receipt.ID, invocation.Settlement{
		Status: api.InvocationStatusCompleted, Invoked: true,
		EvidenceKind: string(contract.Evidence()), EvidenceRef: "message-1", OwnerRef: "job-1",
	})
	testutil.FailErr(t, "settle receipt", err)
	if settled.Status != api.InvocationStatusCompleted || settled.Evidence.OwnerRef != "job-1" || !settled.WasInvoked() {
		t.Fatalf("settled receipt = %+v", settled)
	}
	if _, err := recorder.Settle(t.Context(), receipt.ID, invocation.Settlement{
		Status: api.InvocationStatusError, EvidenceKind: "error",
		Failure: &api.InvocationFailure{Code: "TOOL_OWNER_FAILED", Class: "owner_error"},
	}); err == nil {
		t.Fatal("second settlement succeeded")
	}
	items, err := recorder.ListSession(t.Context(), "session-1")
	testutil.FailErr(t, "list receipts", err)
	if len(items) != 1 || items[0].ContractDigest != contract.Digest() {
		t.Fatalf("items = %+v", items)
	}
}

func TestSQLRecorderInterruptsRunningReceipts(t *testing.T) {
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "session-1", testdbseed.DefaultProjectID)
	contract, ok := toolcontract.Lookup("read")
	if !ok {
		t.Fatal("read contract is not declared")
	}
	recorder := invocation.NewSQLRecorder(database)
	_, err := recorder.Begin(t.Context(), invocation.Start{
		ProjectID: testdbseed.DefaultProjectID, SessionID: "session-1",
		ToolCallID: "call-1", ToolName: "read", Args: map[string]any{"path": "README.md"}, Contract: contract,
	})
	testutil.FailErr(t, "begin receipt", err)
	count, err := recorder.InterruptRunning(t.Context())
	testutil.FailErr(t, "interrupt receipts", err)
	if count != 1 {
		t.Fatalf("interrupted = %d want 1", count)
	}
	items, err := recorder.ListSession(t.Context(), "session-1")
	testutil.FailErr(t, "list receipts", err)
	if len(items) != 1 || items[0].Status != api.InvocationStatusInterrupted || items[0].Evidence.Kind != "recovery" ||
		items[0].Failure == nil || items[0].Failure.Code != "TOOL_OWNER_INTERRUPTED" || !items[0].Failure.Retryable {
		t.Fatalf("items = %+v", items)
	}
}

func TestSQLRecorderInterruptsOnlyStoppedSessionReceipts(t *testing.T) {
	database := testdbfixture.Open(t, "store.db")
	for _, sessionID := range []string{"session-stop", "session-live"} {
		testdbseed.InsertSession(t, database, sessionID, testdbseed.DefaultProjectID)
	}
	contract, ok := toolcontract.Lookup("read")
	if !ok {
		t.Fatal("read contract is not declared")
	}
	recorder := invocation.NewSQLRecorder(database)
	for _, sessionID := range []string{"session-stop", "session-live"} {
		_, err := recorder.Begin(t.Context(), invocation.Start{
			ProjectID:  testdbseed.DefaultProjectID,
			SessionID:  sessionID,
			ToolCallID: "call-" + sessionID,
			ToolName:   "read",
			Args:       map[string]any{"path": "README.md"},
			Contract:   contract,
		})
		testutil.FailErr(t, "begin receipt", err)
	}
	count, err := recorder.InterruptRunningSession(t.Context(), "session-stop")
	testutil.FailErr(t, "interrupt stopped session", err)
	if count != 1 {
		t.Fatalf("interrupted = %d, want one", count)
	}
	stopped, err := recorder.ListSession(t.Context(), "session-stop")
	testutil.FailErr(t, "list stopped session", err)
	live, err := recorder.ListSession(t.Context(), "session-live")
	testutil.FailErr(t, "list live session", err)
	if stopped[0].Status != api.InvocationStatusInterrupted || stopped[0].Evidence.Kind != "user_stop" {
		t.Fatalf("stopped receipt = %+v", stopped[0])
	}
	if live[0].Status != api.InvocationStatusRunning {
		t.Fatalf("other session receipt status = %q, want running", live[0].Status)
	}
}

func TestSQLRecorderPersistsTypedFailure(t *testing.T) {
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "session-1", testdbseed.DefaultProjectID)
	contract, ok := toolcontract.Lookup("command")
	if !ok {
		t.Fatal("command contract is not declared")
	}
	recorder := invocation.NewSQLRecorder(database)
	receipt, err := recorder.Begin(t.Context(), invocation.Start{
		ProjectID: testdbseed.DefaultProjectID, SessionID: "session-1",
		ToolCallID: "call-1", ToolName: "command", Args: map[string]any{"command": "false"}, Contract: contract,
	})
	testutil.FailErr(t, "begin receipt", err)
	settled, err := recorder.Settle(t.Context(), receipt.ID, invocation.Settlement{
		Status: api.InvocationStatusError, Invoked: true, EvidenceKind: "error",
		Failure: &api.InvocationFailure{
			Code: "TOOL_OWNER_FAILED", Class: "owner_error", Retryable: false, OwnerRef: "process-1",
		},
	})
	testutil.FailErr(t, "settle failure", err)
	if settled.Failure == nil || settled.Failure.Class != "owner_error" || settled.Failure.OwnerRef != "process-1" {
		t.Fatalf("settled failure = %+v", settled)
	}
}

// A source verdict settles with the receipt and is read back from it, not from
// the result body.
func TestSQLRecorderPersistsStatedSourceVerdict(t *testing.T) {
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "session-1", testdbseed.DefaultProjectID)
	contract, ok := toolcontract.Lookup("verify")
	if !ok {
		t.Fatal("verify contract is not declared")
	}
	recorder := invocation.NewSQLRecorder(database)
	receipt, err := recorder.Begin(t.Context(), invocation.Start{
		ProjectID: testdbseed.DefaultProjectID, SessionID: "session-1",
		ToolCallID: "call-1", ToolName: "verify",
		Args: map[string]any{"command": "./task check"}, Contract: contract,
	})
	testutil.FailErr(t, "begin receipt", err)
	settled, err := recorder.Settle(t.Context(), receipt.ID, invocation.Settlement{
		Status: api.InvocationStatusCompleted, Invoked: true, EvidenceKind: "attempt",
		SourceRevision: "boot-1:7", SourceRootDigest: "digest-1",
		SourceVerdict: api.SourceVerdictPassed,
	})
	testutil.FailErr(t, "settle verdict", err)
	if settled.SourceVerdict != api.SourceVerdictPassed {
		t.Fatalf("settled verdict = %q, want %q", settled.SourceVerdict, api.SourceVerdictPassed)
	}
	listed, err := recorder.ListSession(t.Context(), "session-1")
	testutil.FailErr(t, "list session receipts", err)
	if len(listed) != 1 || listed[0].SourceVerdict != api.SourceVerdictPassed {
		t.Fatalf("ledger verdict = %+v", listed)
	}
}

// The ledger accepts only terminal readings.
func TestSQLRecorderRefusesUnknownSourceVerdict(t *testing.T) {
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "session-1", testdbseed.DefaultProjectID)
	contract, ok := toolcontract.Lookup("verify")
	if !ok {
		t.Fatal("verify contract is not declared")
	}
	recorder := invocation.NewSQLRecorder(database)
	receipt, err := recorder.Begin(t.Context(), invocation.Start{
		ProjectID: testdbseed.DefaultProjectID, SessionID: "session-1",
		ToolCallID: "call-1", ToolName: "verify",
		Args: map[string]any{"command": "./task check"}, Contract: contract,
	})
	testutil.FailErr(t, "begin receipt", err)
	if _, err := recorder.Settle(t.Context(), receipt.ID, invocation.Settlement{
		Status: api.InvocationStatusCompleted, Invoked: true, EvidenceKind: "attempt",
		SourceVerdict: "probably-fine",
	}); err == nil {
		t.Fatal("ledger accepted a verdict that is not a terminal reading")
	}
}

func TestSQLRecorderInterruptsByStartStateAndRecoveryPolicy(t *testing.T) {
	for _, toolName := range []string{"read", "write"} {
		for _, stage := range []string{"before_start", "during_work", "after_work"} {
			for _, mode := range []string{"restart", "user_stop"} {
				t.Run(toolName+"/"+stage+"/"+mode, func(t *testing.T) {
					database := testdbfixture.Open(t, "store.db")
					testdbseed.InsertSession(t, database, "session-1", testdbseed.DefaultProjectID)
					contract, ok := toolcontract.Lookup(toolName)
					if !ok {
						t.Fatalf("%s contract is not declared", toolName)
					}
					recorder := invocation.NewSQLRecorder(database)
					receipt, err := recorder.Begin(t.Context(), invocation.Start{
						ProjectID: testdbseed.DefaultProjectID, SessionID: "session-1",
						ToolCallID: "call-1", ToolName: toolName,
						Args: map[string]any{"path": "README.md"}, Contract: contract,
					})
					testutil.FailErr(t, "begin receipt", err)
					if !receipt.NotInvoked() || receipt.OwnerStarted {
						t.Fatalf("new receipt = %+v, want owner_started=false invoked=false", receipt)
					}
					if stage == "during_work" || stage == "after_work" {
						testutil.FailErr(t, "mark started", recorder.MarkStarted(t.Context(), receipt.ID))
					}
					if stage == "after_work" {
						_, err = recorder.Settle(t.Context(), receipt.ID, invocation.Settlement{
							Status: api.InvocationStatusCompleted, Invoked: true,
							EvidenceKind: string(contract.Evidence()),
						})
						testutil.FailErr(t, "settle receipt", err)
					}
					var count int64
					if mode == "restart" {
						count, err = recorder.InterruptRunning(t.Context())
					} else {
						count, err = recorder.InterruptRunningSession(t.Context(), "session-1")
					}
					testutil.FailErr(t, "interrupt receipts", err)
					items, err := recorder.ListSession(t.Context(), "session-1")
					testutil.FailErr(t, "list receipts", err)
					if len(items) != 1 {
						t.Fatalf("items = %d, want 1", len(items))
					}
					got := items[0]
					switch stage {
					case "before_start":
						if count != 1 || got.Status != api.InvocationStatusInterrupted || got.OwnerStarted || !got.NotInvoked() {
							t.Fatalf("before_start receipt = %+v (count=%d)", got, count)
						}
						if got.Failure == nil || !got.Failure.Retryable {
							t.Fatalf("before_start failure = %+v, want retryable=true", got.Failure)
						}
						if err := recorder.MarkStarted(t.Context(), receipt.ID); err == nil {
							t.Fatal("MarkStarted succeeded after interruption")
						}
					case "during_work":
						wantRetryable := contract.Recovery() == toolcontract.RecoveryNone
						if count != 1 || got.Status != api.InvocationStatusInterrupted || !got.OwnerStarted || !got.InvokedUnknown() {
							t.Fatalf("during_work receipt = %+v (count=%d)", got, count)
						}
						if got.Failure == nil || got.Failure.Retryable != wantRetryable {
							t.Fatalf("during_work failure = %+v, want retryable=%v", got.Failure, wantRetryable)
						}
					case "after_work":
						if count != 0 || got.Status != api.InvocationStatusCompleted || !got.OwnerStarted || !got.WasInvoked() || got.Failure != nil {
							t.Fatalf("after_work receipt = %+v (count=%d)", got, count)
						}
					}
				})
			}
		}
	}
}

func TestSQLInterruptRetryableMatchesContractAcrossEveryPolicyAndStartState(t *testing.T) {
	for _, scope := range []string{"global", "session"} {
		for _, policy := range toolcontract.AllRecoveryPolicyValues() {
			for _, ownerStarted := range []bool{false, true} {
				name := scope + "/" + string(policy) + "/started="
				if ownerStarted {
					name += "true"
				} else {
					name += "false"
				}
				t.Run(name, func(t *testing.T) {
					database := testdbfixture.Open(t, "store.db")
					testdbseed.InsertSession(t, database, "session-1", testdbseed.DefaultProjectID)
					q := db.New(database)
					id := "rcpt-" + scope + "-" + string(policy)
					startedInt := int64(0)
					invoked := sql.NullInt64{Int64: 0, Valid: true}
					if ownerStarted {
						startedInt = 1
						invoked = sql.NullInt64{}
					}
					_, err := database.ExecContext(t.Context(), `
						INSERT INTO invocation_receipts (
							id, project_id, session_id, tool_call_id, tool_name, contract_digest, args_digest,
							owner, lifecycle, reversibility, evidence_policy, recovery_policy,
							status, owner_started, invoked, started_at
						) VALUES (?, ?, ?, 'tc-1', 'write', 'cd', 'ad', 'filesystem', 'effect_attempt', 'reversible', 'attempt', ?, 'running', ?, ?, '2026-01-01T00:00:00Z')`,
						id, testdbseed.DefaultProjectID, "session-1", string(policy), startedInt, invoked)
					testutil.FailErr(t, "seed running receipt", err)

					settledAt := sql.NullString{String: "2026-01-01T00:01:00Z", Valid: true}
					var count int64
					if scope == "global" {
						count, err = q.InterruptRunningInvocationReceipts(t.Context(), settledAt)
					} else {
						count, err = q.InterruptRunningSessionInvocationReceipts(t.Context(), db.InterruptRunningSessionInvocationReceiptsParams{
							SettledAt: settledAt, SessionID: "session-1",
						})
					}
					testutil.FailErr(t, "interrupt running receipts", err)
					if count != 1 {
						t.Fatalf("interrupted count = %d, want 1", count)
					}
					row, err := q.GetInvocationReceipt(t.Context(), id)
					testutil.FailErr(t, "read interrupted receipt", err)
					want := toolcontract.InterruptedRetryable(policy, ownerStarted)
					if (row.FailureRetryable == 1) != want {
						t.Fatalf("SQL failure_retryable = %d, want %v (policy=%s ownerStarted=%v)", row.FailureRetryable, want, policy, ownerStarted)
					}
				})
			}
		}
	}
}
