package watch_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/invocation"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

// Bind through the same submission, turn, output and invocation writers used
// during dispatch. A chat provenance row by itself grants no attribution.
func bindSourceCalls(t *testing.T, h *standingHarness, run watch.WatchRun) {
	t.Helper()
	ctx := t.Context()
	st := sessionstore.NewSQL(h.db)
	st.SetDataDir(t.TempDir())
	_, _, err := st.Submissions.PutPromptSubmission(ctx, sessionstore.PromptSubmission{
		ID: run.RunID, ProjectID: h.projectID, SessionID: run.SessionID, SubmittedBy: h.ownerID,
		Origin: sessionstore.PromptSubmissionOriginUser, InputDigest: "watch", InputJSON: `{}`,
	})
	testutil.FailErr(t, "persist run submission", err)
	turn, err := st.Turns.BeginTurn(ctx, sessionstore.TurnStart{
		ProjectID: h.projectID, SessionID: run.SessionID, Origin: sessionstore.TurnOriginUser, SubmissionIDs: []string{run.RunID}, InputJSON: `{}`,
	})
	testutil.FailErr(t, "begin submitted turn", err)
	out, err := st.Turns.SettleModelOutput(ctx, sessionstore.ModelOutput{ID: "source-plan", TurnAttemptID: turn.Attempt.ID, SessionID: run.SessionID, Iteration: 1, MessageID: "source-message", Content: "Plan"})
	testutil.FailErr(t, "settle tool plan", err)
	testutil.FailErr(t, "project tool plan", st.Transcript.AppendMessages(ctx, run.SessionID, api.Message{ID: out.MessageID, Role: api.MessageRoleAssistant, Content: out.Content}))
	recorder := invocation.NewSQLRecorder(h.db)
	for _, call := range []struct{ id, tool string }{{"write", "command"}, {"format", "command"}, {"delegate", "task"}} {
		contract, ok := toolcontract.Lookup(call.tool)
		if !ok {
			t.Fatalf("unknown tool %s", call.tool)
		}
		_, err = recorder.Begin(ctx, invocation.Start{
			ProjectID: h.projectID, SessionID: run.SessionID, AssistantMessageID: out.MessageID,
			ToolCallID: call.id, ToolName: call.tool, Contract: contract, Args: map[string]any{},
		})
		testutil.FailErr(t, "begin source invocation", err)
	}
	testutil.FailErr(t, "delegate work", worker.NewSQLStore(h.db).InsertTask(ctx, api.WorkerTask{
		ID: "source-job", ParentSessionID: run.SessionID, SourceToolCallID: "delegate", ProjectID: h.projectID,
		AgentType: "implementer", Prompt: "Review", Brief: "Review",
	}))
	testutil.FailErr(t, "settle source turn", st.Turns.SettleTurn(ctx, turn.Turn.ID, turn.Attempt.ID, sessionstore.TurnStatusComplete, out.ID, "{}", ""))
	var bound string
	testutil.FailErr(t, "read delegated run", h.db.QueryRowContext(ctx, `SELECT run_id FROM watch_run_workers WHERE job_id='source-job'`).Scan(&bound))
	if bound != run.RunID {
		t.Fatalf("job submitted by %q attributed to %q", run.RunID, bound)
	}
}

func TestInvocationAndRunBindingAreAtomic(t *testing.T) {
	h := newStandingHarness(t, time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC))
	ctx := t.Context()
	sw, err := h.engine.Create(ctx, h.ownerID, watch.StandingWatchInput{
		ProjectID: h.projectID, Name: "Review", Prompt: "Review",
		Conditions: []awaitstore.Condition{{Kind: "file_change", Root: "repo", Path: "watched.txt"}},
	})
	testutil.FailErr(t, "create watch", err)
	run, err := h.engine.RunNow(ctx, h.ownerID, h.projectID, sw.WatchID, sw.Revision)
	testutil.FailErr(t, "start run", err)
	bindSourceCalls(t, h, run)
	_, err = h.db.ExecContext(ctx, `CREATE TRIGGER reject_binding BEFORE INSERT ON watch_run_invocations BEGIN SELECT RAISE(ABORT,'binding unavailable'); END`)
	testutil.FailErr(t, "inject binding failure", err)
	contract, ok := toolcontract.Lookup("command")
	if !ok {
		t.Fatal("missing command contract")
	}
	input := invocation.Start{
		ProjectID: h.projectID, SessionID: run.SessionID, AssistantMessageID: "source-message", ToolCallID: "retry", ToolName: "command", Contract: contract, Args: map[string]any{},
	}
	recorder := invocation.NewSQLRecorder(h.db)
	if receipt, err := recorder.Begin(ctx, input); err == nil || receipt != nil {
		t.Fatalf("submitted with failed binding: %v %v", receipt, err)
	}
	_, err = h.db.ExecContext(ctx, "DROP TRIGGER reject_binding")
	testutil.FailErr(t, "restore writer", err)
	_, err = recorder.Begin(ctx, input)
	testutil.FailErr(t, "retry same invocation after rollback", err)
}

func TestStandingSourceReversalSurvivesRestart(t *testing.T) {
	for _, kind := range []string{"git_ref", "file_change"} {
		t.Run(kind, func(t *testing.T) {
			h := newStandingHarness(t, time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC))
			ctx := t.Context()
			c := awaitstore.Condition{Kind: kind, Root: "repo"}
			if kind == "git_ref" {
				c.Ref = "refs/heads/main"
			} else {
				c.Path = "watched.txt"
			}
			sw, err := h.engine.Create(ctx, h.ownerID, watch.StandingWatchInput{ProjectID: h.projectID, Name: "Change watcher", Prompt: "Review", Conditions: []awaitstore.Condition{c}})
			testutil.FailErr(t, "create watch", err)
			for i, value := range []string{"2", "1", "2"} {
				h.clock.Advance(20 * time.Minute)
				name, body := c.Path, "v"+value+"\n"
				if kind == "git_ref" {
					name = filepath.Join(".git", c.Ref)
					body = strings.Repeat(value, 40) + "\n"
				}
				testutil.FailErr(t, "change source", os.WriteFile(filepath.Join(h.rootDir, name), []byte(body), 0o644))
				for range 2 {
					testutil.FailErr(t, "observe change", h.store.NotifyWorkspaceChange(ctx, h.projectID, h.rootDir))
				}
				runs, _, err := h.engine.ListRuns(ctx, h.projectID, sw.WatchID, "", 10)
				testutil.FailErr(t, "read runs", err)
				if len(runs) != i+1 || runs[0].Status != watch.RunRunning {
					t.Fatalf("change %d: %+v", i+1, runs)
				}
				testutil.FailErr(t, "settle", h.engine.SettleRun(ctx, runs[0].SessionID, watch.RunCompleted))
				if i == 1 {
					testutil.FailErr(t, "recover after reversal", h.store.Recover(ctx))
				}
			}
		})
	}
}
