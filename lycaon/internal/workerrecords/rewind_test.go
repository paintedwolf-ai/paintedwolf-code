package workerrecords_test

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestRewindAccountsForUndoneResults rewinds past worker dispatches whose
// results were never shown. Recovery raises what the reopened store still
// reports as unaccounted.
func TestRewindAccountsForUndoneResults(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "rewind.db")
	database := testdbfixture.OpenPath(t, path)
	testdbseed.InsertSession(t, database, coordSession, testdbseed.DefaultProjectID)
	f := &fixture{
		db: database, store: workerrecords.New(database),
		coord: workerrecords.Actor{SessionID: coordSession, Role: workerrecords.RoleCoordinator, PrincipalID: coordSession},
	}
	sessions := store.NewSQL(database)
	appendMessage := func(msg api.Message) {
		t.Helper()
		testutil.FailErr(t, "append "+msg.ID, sessions.Transcript.AppendMessages(ctx, coordSession, msg))
	}
	workers := map[string]string{}
	finish := func(name, checkpoint string) {
		t.Helper()
		job := "job-" + name
		w, _ := f.workerWithRound(t, name, "child-"+name, job)
		workers[name] = w.WorkerID
		appendMessage(api.Message{ID: "dispatch-" + name, Role: api.MessageRoleTool, Content: "enqueued", ToolResult: &api.ToolResult{
			Tool: "task", ToolCallID: "call-" + name, Content: "enqueued", Dispatch: &api.WorkerDispatch{WorkerID: job},
		}})
		f.insertResult(t, "result-"+name, job)
		f.settle(t, job, checkpoint)
	}
	finish("kept", "")
	appendMessage(api.Message{ID: "anchor", Role: api.MessageRoleUser, Content: "next"})
	finish("undone", "")
	finish("changed", "checkpoint")
	finish("asking", "")
	_, err := database.ExecContext(ctx, `INSERT INTO worker_decisions(child_session_id, job_id, decision_json, created_at) VALUES('child-asking', 'job-asking', '{}', ?)`, stamp())
	testutil.FailErr(t, "store open decision", err)

	testutil.FailErr(t, "prepare rewind", sessions.Rewind.PrepareRewind(ctx, store.RewindOperation{ID: "rewind", SessionID: coordSession, AnchorMessageID: "anchor", InputDigest: "test"}))
	testutil.FailErr(t, "apply rewind files", sessions.Rewind.SetRewindPhase(ctx, "rewind", store.RewindFilesApplied, ""))
	_, err = sessions.Rewind.CommitRewind(ctx, "rewind", coordSession, "anchor", api.RewindSessionResponse{})
	testutil.FailErr(t, "commit rewind", err)
	testutil.FailErr(t, "close store", database.Close())

	reopened := workerrecords.New(testdbfixture.OpenPath(t, path))
	for name, raised := range map[string]bool{"kept": true, "undone": false, "changed": true, "asking": true} {
		summary, err := reopened.ReadStateSummary(ctx, f.coord, workers[name])
		testutil.FailErr(t, "read "+name, err)
		if got := len(summary.UnaccountedJobs) == 1; got != raised {
			t.Errorf("%s worker raised = %v, want %v", name, got, raised)
		}
		if summary.HasOpenChanges != (name == "changed") {
			t.Errorf("%s worker has open changes = %v", name, summary.HasOpenChanges)
		}
	}
}
