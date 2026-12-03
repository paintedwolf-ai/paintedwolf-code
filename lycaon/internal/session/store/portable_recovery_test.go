package store

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPortableRecoveryClaimSurvivesCheckpointsAndRestart(t *testing.T) {
	ctx := t.Context()
	st := openTurnSQLStore(t)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	input := TurnStart{SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: TurnOriginUser, InputJSON: "{}"}
	exec, err := st.Turns.BeginTurn(ctx, input)
	testutil.FailErr(t, "begin human turn", err)
	claim := func(attempt, call string) bool {
		ok, err := st.Turns.ClaimPortableRecovery(ctx, exec.Turn.ID, attempt, call)
		if err != nil {
			t.Errorf("claim: %v", err)
		}
		return ok
	}
	if claim("stale", "call") || claim(exec.Attempt.ID, "") {
		t.Fatal("reserved without a live call and attempt")
	}
	var wg sync.WaitGroup
	results := make(chan bool, 2)
	for range 2 {
		wg.Add(1)
		go func() { defer wg.Done(); results <- claim(exec.Attempt.ID, "failed-call") }()
	}
	wg.Wait()
	firstClaim, secondClaim := <-results, <-results
	if firstClaim == secondClaim {
		t.Fatal("expected exactly one reservation")
	}
	testutil.FailErr(t, "cross model checkpoint", st.Turns.CheckpointTurn(ctx, exec.Turn.ID, exec.Attempt.ID, TurnPhaseTools, `{"model_output_id":"next"}`))
	if claim(exec.Attempt.ID, "later-call") {
		t.Fatal("fresh phase duplicated recovery")
	}
	resumed, err := st.Turns.RecoverTurnsForSession(ctx, sess.ID)
	testutil.FailErr(t, "recover interrupted turns", err)
	if len(resumed) != 0 {
		t.Fatalf("restarted consumed recovery: %+v", resumed)
	}
	status, err := st.Turns.LatestTurnStatus(ctx, sess.ID)
	testutil.FailErr(t, "recovered status", err)
	if status != TurnStatusInterrupted {
		t.Fatalf("turn status %s", status)
	}
	newTurn, err := st.Turns.BeginTurn(ctx, input)
	testutil.FailErr(t, "begin new human request", err)
	ok, err := st.Turns.ClaimPortableRecovery(ctx, newTurn.Turn.ID, newTurn.Attempt.ID, "new-call")
	testutil.FailErr(t, "claim new request", err)
	if !ok {
		t.Fatal("separate new request cannot recover")
	}
}

func TestPortableReplacementSurvivesFailedCloseout(t *testing.T) {
	ctx := t.Context()
	st := openTurnSQLStore(t)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "session", err)
	turn, err := st.Turns.BeginTurn(ctx, TurnStart{SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: TurnOriginUser, InputJSON: "{}"})
	testutil.FailErr(t, "turn", err)
	link := &promptresult.PortableReplacement{OriginalCallID: "original", ProgressReceiptID: "progress", ProgressStamp: "stamp", ToolCallID: "normal-invocation", Action: &promptresult.RecoveryStageOutcome{CallID: "action", FinishReason: "eos", CompletionTokens: 25}}
	save := func() error { return st.Turns.LinkPortableReplacement(ctx, turn.Turn.ID, turn.Attempt.ID, link) }
	if save() == nil {
		t.Fatal("linked without reservation")
	}
	claimed, err := st.Turns.ClaimPortableRecovery(ctx, turn.Turn.ID, turn.Attempt.ID, "original")
	testutil.FailErr(t, "claim", err)
	if !claimed {
		t.Fatal("expected reservation")
	}
	if save() == nil {
		t.Fatal("linked after original progress disappeared")
	}
	_, err = st.core.db.ExecContext(ctx, "INSERT INTO session_progress(session_id,updated_at) VALUES(?,?)", sess.ID, "newer")
	testutil.FailErr(t, "install new progress revision", err)
	if save() == nil {
		t.Fatal("linked against a stale progress revision")
	}
	link.ProgressStamp = "newer"
	testutil.FailErr(t, "link action before dispatch", save())
	if save() == nil {
		t.Fatal("linked another replacement")
	}
	settled, err := st.Turns.FinishTurn(ctx, turn.Turn.ID, turn.Attempt.ID, TurnStatusFailed, "", "", "closeout unavailable")
	testutil.FailErr(t, "settle failed continuation", err)
	var out promptresult.Result
	testutil.FailErr(t, "read failure evidence", json.Unmarshal([]byte(settled.ResultJSON), &out))
	if out.PortableReplacement == nil || out.PortableReplacement.ProgressReceiptID != "progress" || out.PortableReplacement.ToolCallID != "normal-invocation" || out.PortableReplacement.Plan != nil {
		t.Fatalf("lost direct action evidence: %s", settled.ResultJSON)
	}
}

func TestMemoryFailurePublishesOnlyTheCurrentPortableReceipt(t *testing.T) {
	for _, tc := range []struct {
		name, tool, invocation string
		later                  api.Message
		visible                bool
	}{
		{name: "command", tool: "command", invocation: "completed", visible: true},
		{name: "python after progress", tool: "python", invocation: "completed", later: api.Message{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "update_progress"}}, visible: true},
		{name: "missing receipt", tool: "command"},
		{name: "rejected", tool: "python", invocation: "rejected"},
		{name: "subsequent human", tool: "python", invocation: "completed", later: api.Message{Role: api.MessageRoleUser, Content: "new request"}},
		{name: "subsequent answer", tool: "command", invocation: "completed", later: api.Message{Role: api.MessageRoleAssistant, Content: "the final reply"}},
		{name: "another effect", tool: "command", invocation: "completed", later: api.Message{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "python"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			st := openTurnSQLStore(t)
			sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "session", err)
			turn, err := st.Turns.BeginTurn(ctx, TurnStart{SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: TurnOriginUser, InputJSON: "{}"})
			testutil.FailErr(t, "turn", err)
			_, err = st.Turns.ClaimPortableRecovery(ctx, turn.Turn.ID, turn.Attempt.ID, "original")
			testutil.FailErr(t, "claim", err)
			link := &promptresult.PortableReplacement{OriginalCallID: "original", ToolCallID: "release", Action: &promptresult.RecoveryStageOutcome{CallID: "replacement"}}
			testutil.FailErr(t, "link", st.Turns.LinkPortableReplacement(ctx, turn.Turn.ID, turn.Attempt.ID, link))
			if tc.invocation != "" {
				_, err = st.core.db.ExecContext(ctx, `INSERT INTO invocation_receipts(id,project_id,session_id,tool_call_id,tool_name,contract_digest,args_digest,owner,lifecycle,reversibility,evidence_policy,recovery_policy,status,invoked,started_at)
					VALUES ('receipt',?,?,'release',?,'contract','digest','processes','effect_attempt','recoverable','attempt','abandon',?,1,'now')`, sess.ProjectID, sess.ID, tc.tool, tc.invocation)
				testutil.FailErr(t, "normal invocation", err)
			}
			tool := api.Message{Role: api.MessageRoleTool, Origin: api.MessageOriginTool, ToolResult: &api.ToolResult{Tool: tc.tool, ToolCallID: "release", Content: "sensitive stdout", Invocation: &api.InvocationReceipt{ID: "receipt"}}}
			testutil.FailErr(t, "result", st.Transcript.AppendMessages(ctx, sess.ID, tool))
			if tc.later.Role != "" {
				testutil.FailErr(t, "later", st.Transcript.AppendMessages(ctx, sess.ID, tc.later))
			}
			testutil.FailErr(t, "settle", st.Turns.SettleMemoryInterruptedTurn(ctx, turn.Turn.ID, turn.Attempt.ID, "native memory refused"))
			row, err := st.core.queries.GetTurn(ctx, turn.Turn.ID)
			testutil.FailErr(t, "settled turn", err)
			var result promptresult.Result
			testutil.FailErr(t, "read result", json.Unmarshal([]byte(row.ResultJson.String), &result))
			if row.Status != "failed" || row.Error != "native memory refused" || result.PortableReplacement == nil || (result.MessageID != "") != tc.visible {
				t.Fatalf("settlement: %+v / %+v", row, result)
			}
			if tc.visible {
				msg, err := st.Transcript.GetMessage(ctx, sess.ID, result.MessageID)
				testutil.FailErr(t, "notice", err)
				if msg.Origin != api.MessageOriginHost || strings.Contains(msg.Content, "sensitive") || !strings.Contains(msg.Content, "finish its reply") || result.PortableReplacement.InvocationReceiptID != "receipt" {
					t.Fatalf("notice %+v; result %+v", msg, result)
				}
			}
			if st.Turns.SettleMemoryInterruptedTurn(ctx, turn.Turn.ID, turn.Attempt.ID, "duplicate") == nil {
				t.Fatal("settled an old attempt twice")
			}
		})
	}
}
