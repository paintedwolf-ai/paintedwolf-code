package watch

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/repochange"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// BindSourceInvocations projects a submitted run through the real turn and receipt writers.
func BindSourceInvocations(t *testing.T, database db.ReadHandle, projectID, ownerID string, run WatchRun) {
	t.Helper()
	ctx := t.Context()
	st := sessionstore.NewSQL(database)
	st.SetDataDir(t.TempDir())
	_, _, err := st.Submissions.PutPromptSubmission(ctx, sessionstore.PromptSubmission{
		ID: run.RunID, ProjectID: projectID, SessionID: run.SessionID, SubmittedBy: ownerID,
		Origin: sessionstore.PromptSubmissionOriginUser, InputDigest: "watch", InputJSON: `{}`,
	})
	testutil.FailErr(t, "persist run submission", err)
	turn, err := st.Turns.BeginTurn(ctx, sessionstore.TurnStart{
		ProjectID: projectID, SessionID: run.SessionID, Origin: sessionstore.TurnOriginUser, SubmissionIDs: []string{run.RunID}, InputJSON: `{}`,
	})
	testutil.FailErr(t, "begin submitted turn", err)
	out, err := st.Turns.SettleModelOutput(ctx, sessionstore.ModelOutput{ID: "source-plan", TurnAttemptID: turn.Attempt.ID, SessionID: run.SessionID, Iteration: 1, MessageID: "source-message", Content: "Plan"})
	testutil.FailErr(t, "settle tool plan", err)
	testutil.FailErr(t, "project tool plan", st.Transcript.AppendMessages(ctx, run.SessionID, api.Message{ID: out.MessageID, Role: api.MessageRoleAssistant, Content: out.Content}))
	recorder := invocation.NewSQLRecorder(database)
	for _, call := range []struct{ id, tool string }{{"write", "command"}, {"format", "command"}, {"delegate", "command"}} {
		contract, ok := toolcontract.Lookup(call.tool)
		if !ok {
			t.Fatalf("unknown tool %s", call.tool)
		}
		_, err = recorder.Begin(ctx, invocation.Start{
			ProjectID: projectID, SessionID: run.SessionID, AssistantMessageID: out.MessageID,
			ToolCallID: call.id, ToolName: call.tool, Contract: contract, Args: map[string]any{},
		})
		testutil.FailErr(t, "begin source invocation", err)
	}
	testutil.FailErr(t, "settle source turn", st.Turns.SettleTurnWithHandoff(ctx, turn.Turn.ID, turn.Attempt.ID, sessionstore.TurnStatusComplete, false, out.ID, "{}", "", ""))
}

// FormatWatchedFile captures the formatter through normal disk reconciliation.
func FormatWatchedFile(t *testing.T, database db.Handle, ledger *sourceledger.Store, projectID, rootID, root, sessionID, content string) {
	t.Helper()
	ctx := t.Context()
	window, err := ledger.Commands.OpenCommandWindow(ctx, sourceledger.CommandWindowInput{
		ProjectID: projectID, Roots: []sourceledger.RootSpec{{ID: rootID, Path: root}},
		SessionID: sessionID, Turn: 1, ToolCallID: "format", ToolName: "command", CommandLine: "format watched.txt",
	})
	testutil.FailErr(t, "open formatter window", err)
	testutil.FailErr(t, "format watched file", os.WriteFile(filepath.Join(root, "watched.txt"), []byte(content), 0o644))
	repochange.Notify(ctx, repochange.Event{ProjectDir: root, Kind: repochange.WorktreeChanged, Paths: []string{"watched.txt"}, Source: repochange.SourceWatcher})
	testutil.FailErr(t, "close formatter window", window.Close(ctx))
	testutil.AwaitClosed(t, "settle formatter window", window.Settled())
	var captured bool
	testutil.FailErr(t, "read captured formatter", database.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM source_operations
 WHERE project_id=? AND session_id=? AND tool_call_id='format' AND command_window_id IS NOT NULL AND cause='command_window')`, projectID, sessionID).Scan(&captured))
	if !captured || !window.IsSettled() {
		t.Fatal("formatter change was not captured by its command window")
	}
}
