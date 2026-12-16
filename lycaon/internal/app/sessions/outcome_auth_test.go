package sessions

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/rules"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

type outcomeAuthRuleSpy struct {
	calls       []rules.EvalContext
	denyTool    string
	denyTarget  string
	deniedCount int
}

func (s *outcomeAuthRuleSpy) Evaluate(_ context.Context, eval rules.EvalContext) (*rules.RuleOutcome, error) {
	s.calls = append(s.calls, eval)
	if s.denyTool != "" && eval.ToolName == s.denyTool {
		s.deniedCount++
		return &rules.RuleOutcome{Allowed: false, RejectCode: "POLICY_REVOKED", Message: "revoked"}, nil
	}
	if s.denyTarget != "" {
		if h, _ := eval.ToolArgs["handle"].(string); h == s.denyTarget {
			s.deniedCount++
			return &rules.RuleOutcome{Allowed: false, RejectCode: "TARGET_REVOKED", Message: "target revoked"}, nil
		}
		if id, _ := eval.ToolArgs["id"].(string); id == s.denyTarget {
			s.deniedCount++
			return &rules.RuleOutcome{Allowed: false, RejectCode: "TARGET_REVOKED", Message: "target revoked"}, nil
		}
	}
	return &rules.RuleOutcome{Allowed: true}, nil
}

func TestProductionOutcomeAuthorizerRestartPermittedAndRevoked(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "outcome-auth-restart.db")
	sqlDB := testdbfixture.OpenPath(t, dbPath)
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())
	st := store.NewSQL(sqlDB)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	contract, ok := toolcontract.Lookup("recall")
	if !ok {
		t.Fatal("recall contract not declared")
	}

	recorder := invocation.NewSQLRecorder(sqlDB)
	outcomes := invocation.NewOutcomeStore(sqlDB, dataDir)

	// Persist a real job.output outcome (for post-restart recovery) and a
	// terminal.output durable held outcome (for post-restart held.call lookup).
	jobArgs := map[string]any{"record": map[string]any{"view": "job.output", "params": map[string]any{"handle": "job-restart-1", "cursor": "0"}}}
	testutil.FailErr(t, "append job assistant call", st.Transcript.AppendMessages(ctx, sess.ID, api.Message{
		ID: "asst-job", Role: api.MessageRoleAssistant,
		ToolCalls: []api.ToolCall{{ID: "call-job", Name: "recall", Args: jobArgs}},
	}))
	jobRec, err := recorder.Begin(ctx, invocation.Start{
		ProjectID: testdbseed.DefaultProjectID, SessionID: sess.ID,
		AssistantMessageID: "asst-job", ToolCallID: "call-job", ToolName: "recall", Args: jobArgs, Contract: contract,
	})
	testutil.FailErr(t, "begin job receipt", err)
	jobTuple := invocation.OutcomeTuple{
		ReceiptID: jobRec.ID, SessionID: sess.ID, ProjectID: testdbseed.DefaultProjectID,
		AssistantMessageID: "asst-job", ToolCallID: "call-job", ToolName: "recall",
		ViewName: "job.output", TargetHandle: "job-restart-1", ArgsDigest: jobRec.ArgsDigest,
	}
	_, err = outcomes.SettleWithOutcome(ctx, recorder, invocation.Settlement{
		Status:       api.InvocationStatusCompleted,
		Invoked:      true,
		EvidenceKind: string(contract.Evidence()),
		EvidenceRef:  "msg-job",
	}, invocation.OutcomeRecord{
		Tuple:   jobTuple,
		Outcome: api.ToolResultOutcomeCompleted,
	}, []byte(`{"view":"job.output","data":{"handle":"job-restart-1","output":"persisted-job-body"}}`))
	testutil.FailErr(t, "settle job outcome", err)

	ptyArgs := map[string]any{"record": map[string]any{"view": "terminal.output", "params": map[string]any{"id": "pty-restart-1"}}}
	testutil.FailErr(t, "append pty assistant call", st.Transcript.AppendMessages(ctx, sess.ID, api.Message{
		ID: "asst-pty", Role: api.MessageRoleAssistant,
		ToolCalls: []api.ToolCall{{ID: "call-pty", Name: "recall", Args: ptyArgs}},
	}))
	ptyRec, err := recorder.Begin(ctx, invocation.Start{
		ProjectID: testdbseed.DefaultProjectID, SessionID: sess.ID,
		AssistantMessageID: "asst-pty", ToolCallID: "call-pty", ToolName: "recall", Args: ptyArgs, Contract: contract,
	})
	testutil.FailErr(t, "begin pty receipt", err)
	ptyTuple := invocation.OutcomeTuple{
		ReceiptID: ptyRec.ID, SessionID: sess.ID, ProjectID: testdbseed.DefaultProjectID,
		AssistantMessageID: "asst-pty", ToolCallID: "call-pty", ToolName: "recall",
		ViewName: "terminal.output", TargetHandle: "pty-restart-1", ArgsDigest: ptyRec.ArgsDigest,
	}
	testutil.FailErr(t, "mark pty held pending", outcomes.MarkHeldPending(ctx, ptyTuple, "held-pty-restart-1"))
	testutil.FailErr(t, "complete pty held outcome", outcomes.CompleteHeldOutcome(ctx, invocation.OutcomeRecord{
		Tuple:      ptyTuple,
		HeldHandle: "held-pty-restart-1",
		HeldState:  "settled",
		Outcome:    api.ToolResultOutcomeCompleted,
	}, []byte(`{"view":"terminal.output","data":{"id":"pty-restart-1","text":"persisted-pty-body"}}`)))

	// Close and reopen the SQLite database to exercise an actual restart with
	// fresh store, OutcomeStore, session.Host, and production newOutcomeAuthorizer.
	testutil.FailErr(t, "close db before restart", sqlDB.Close())
	reopenedDB := testdbfixture.OpenPath(t, dbPath)
	freshStore := store.NewSQL(reopenedDB)
	freshOutcomes := invocation.NewOutcomeStore(reopenedDB, dataDir)
	freshMgr := session.NewHost(freshStore, session.Models{Limits: settings.DefaultSessionLimits()}, nil)
	freshMgr.Coordinator.Guards.SetRuntimeRules(loadProfileRuntimeRules())
	spy := &outcomeAuthRuleSpy{}
	freshMgr.Coordinator.Guards.SetRules(spy)
	prodAuth := newOutcomeAuthorizer(freshStore, freshMgr)

	// 1. Permitted job.output recovery after restart reaches EvaluateInvoke with handle + cursor=0.
	unanswered, err := freshOutcomes.ListCompletedBoundWithoutResult(ctx, sess.ID)
	testutil.FailErr(t, "list unanswered after restart", err)
	var jobItem *invocation.UnansweredBoundOutcome
	for i := range unanswered {
		if unanswered[i].Receipt.ID == jobRec.ID {
			jobItem = &unanswered[i]
			break
		}
	}
	if jobItem == nil {
		t.Fatalf("expected unanswered job.output outcome %s after restart, got %+v", jobRec.ID, unanswered)
	}
	jobView, err := freshOutcomes.LoadUnansweredBody(ctx, *jobItem, prodAuth)
	testutil.FailErr(t, "load permitted job.output after restart", err)
	if len(jobView.Body) == 0 || jobView.Record.Tuple.TargetHandle != "job-restart-1" {
		t.Fatalf("unexpected restarted job outcome: %+v", jobView)
	}
	var sawRecallJob, sawCommandOutputCursor bool
	for _, call := range spy.calls {
		if call.ToolName == "recall" {
			sawRecallJob = true
		}
		if call.ToolName == "command_output" && call.ToolArgs["handle"] == "job-restart-1" && call.ToolArgs["cursor"] == "0" {
			sawCommandOutputCursor = true
		}
	}
	if !sawRecallJob || !sawCommandOutputCursor {
		t.Fatalf("expected production authorizer to evaluate recall and command_output(handle+cursor=0), calls=%+v", spy.calls)
	}

	// 2. Permitted terminal.output durable held lookup after restart reaches EvaluateInvoke with id.
	spy.calls = nil
	ptyView, err := freshOutcomes.LoadByHeldHandle(ctx, sess.ID, testdbseed.DefaultProjectID, "held-pty-restart-1", prodAuth)
	testutil.FailErr(t, "load permitted terminal.output held handle after restart", err)
	if len(ptyView.Body) == 0 || ptyView.Record.Tuple.TargetHandle != "pty-restart-1" {
		t.Fatalf("unexpected restarted pty outcome: %+v", ptyView)
	}
	var sawRecallPTY, sawTerminalReadID bool
	for _, call := range spy.calls {
		if call.ToolName == "recall" {
			sawRecallPTY = true
		}
		if call.ToolName == "terminal_read" && call.ToolArgs["id"] == "pty-restart-1" {
			sawTerminalReadID = true
		}
	}
	if !sawRecallPTY || !sawTerminalReadID {
		t.Fatalf("expected production authorizer to evaluate recall and terminal_read(id), calls=%+v", spy.calls)
	}

	// 3. Revoked target/operation on the SAME session/project after restart fails closed at the policy evaluator.
	spy.denyTarget = "job-restart-1"
	deniedBefore := spy.deniedCount
	if _, err := freshOutcomes.LoadUnansweredBody(ctx, *jobItem, prodAuth); !errors.Is(err, invocation.ErrOutcomeUnauthorized) {
		t.Fatalf("expected ErrOutcomeUnauthorized when job target is revoked, got %v", err)
	}
	if spy.deniedCount != deniedBefore+1 {
		t.Fatalf("expected job target revocation to fail at policy evaluator (deniedCount %d -> %d)", deniedBefore, spy.deniedCount)
	}
	spy.denyTarget = ""
	spy.denyTool = "terminal_read"
	deniedBefore = spy.deniedCount
	if _, err := freshOutcomes.LoadByHeldHandle(ctx, sess.ID, testdbseed.DefaultProjectID, "held-pty-restart-1", prodAuth); !errors.Is(err, invocation.ErrOutcomeUnauthorized) {
		t.Fatalf("expected ErrOutcomeUnauthorized when terminal_read is revoked, got %v", err)
	}
	if spy.deniedCount != deniedBefore+1 {
		t.Fatalf("expected terminal_read revocation to fail at policy evaluator (deniedCount %d -> %d)", deniedBefore, spy.deniedCount)
	}

	// 4. Empty target handle fails closed without invoking policy rules.
	spy.denyTool = ""
	spy.calls = nil
	if err := prodAuth(ctx, invocation.OutcomeTuple{SessionID: sess.ID, ProjectID: testdbseed.DefaultProjectID, ViewName: "job.output"}); !errors.Is(err, invocation.ErrOutcomeUnauthorized) {
		t.Fatalf("expected ErrOutcomeUnauthorized for empty target handle, got %v", err)
	}
	if len(spy.calls) != 0 {
		t.Fatalf("expected empty target handle to fail before policy evaluation, got calls=%+v", spy.calls)
	}
}
