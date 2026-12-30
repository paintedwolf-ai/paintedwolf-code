package watch_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/invocation"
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
	watch.BindSourceInvocations(t, h.db, h.projectID, h.ownerID, run)
	testutil.FailErr(t, "delegate work", worker.NewSQLStore(h.db).InsertTask(ctx, api.WorkerTask{
		ID: "source-job", ParentSessionID: run.SessionID, SourceCall: api.WorkerSourceCall{ID: "delegate"}, ProjectID: h.projectID,
		ExecutionTarget: api.ExecutionTargetLocal, AgentType: "implementer", Prompt: "Review", Brief: "Review",
	}))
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
