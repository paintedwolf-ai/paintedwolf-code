package transcript_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workerresults"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestGetTranscriptPageProjectsWorkerSummaryAcrossSeparatedPagesAndRestart(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	db1, err := db.Open(dbPath)
	testutil.FailErr(t, "open initial db", err)
	testdbseed.InsertProjectRoot(t, db1, testdbseed.DefaultProjectID, t.TempDir())
	repos1 := store.NewSQL(db1)
	svc1 := transcript.New(repos1.Sessions, repos1.Transcript, repos1.Turns, repos1.People, nil)

	sess, err := repos1.Sessions.Create(ctx, api.CreateSessionRequest{
		ProviderID: "fixture",
		Model:      "large",
		Posture:    api.SessionPostureBuild,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	_, err = db1.ExecContext(ctx, `INSERT INTO worker_jobs (id, project_id, parent_session_id, agent_type, prompt, brief, created_at) VALUES (?, ?, ?, 'implementer', 'fixture', 'fixture', '2026-12-20T00:00:00Z')`, "job-cross-page", testdbseed.DefaultProjectID, sess.ID)
	testutil.FailErr(t, "seed worker job", err)

	// Page 1: dispatch assistant+tool pair PLUS an earlier held summary with stale SourceContext.
	cards := workerresults.NewCards(repos1.Transcript, svc1, nil, nil)
	testutil.FailErr(t, "ensure dispatch", cards.Ensure(ctx, sess.ID, workerresults.WorkerDispatchRowInput{
		JobID:          "job-cross-page",
		AgentType:      "implementer",
		ChildSessionID: "child-cross-page",
		ToolCallID:     "call-cross-page",
	}))
	heldEnv := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
		Worker:         "fixer",
		JobID:          "job-cross-page",
		ChildSessionID: "child-cross-page",
		AgentType:      "implementer",
		State:          string(api.WorkerSummaryStatusHeld),
		Summary:        "Paused mid-round",
	})
	testutil.FailErr(t, "project held", cards.ProjectOccurrence(ctx, sess.ID, "job-cross-page", "hold:run:run-cross-page:rev:1", &api.WorkerSummaryMeta{
		WorkerID:       "job-cross-page",
		ChildSessionID: "child-cross-page",
		WorkerName:     "fixer",
		AgentType:      "implementer",
		ResultHandle:   "r-cp-1",
		Round:          1,
		Status:         api.WorkerSummaryStatusHeld,
		Envelope:       heldEnv,
		SourceContext:  &api.SourceContext{Locations: []api.NavigationTarget{{ProjectID: testdbseed.DefaultProjectID, RootID: "stale-root", Path: "stale.go", EntryKind: api.NavigationEntryKindFile, FileID: "fid-stale"}}},
	}))

	// Page 2: intervening message PLUS a newer complete summary with a fresh
	// SourceContext persisted through navigation_refs_json via sql_message_codec.
	testutil.FailErr(t, "append filler", svc1.Append(ctx, sess.ID,
		api.Message{ID: "filler-1", Role: api.MessageRoleUser, Content: "Checking status"},
	))
	doneEnv := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
		Worker:         "fixer",
		JobID:          "job-cross-page",
		ChildSessionID: "child-cross-page",
		AgentType:      "implementer",
		State:          string(api.WorkerSummaryStatusComplete),
		Summary:        "Finished cleanly",
	})
	testutil.FailErr(t, "project complete", cards.Project(ctx, sess.ID, "job-cross-page", &api.WorkerSummaryMeta{
		WorkerID:       "job-cross-page",
		ChildSessionID: "child-cross-page",
		WorkerName:     "fixer",
		AgentType:      "implementer",
		ResultHandle:   "r-cp-1",
		Round:          1,
		Status:         api.WorkerSummaryStatusComplete,
		Envelope:       doneEnv,
		SourceContext:  &api.SourceContext{Locations: []api.NavigationTarget{{ProjectID: testdbseed.DefaultProjectID, RootID: "fresh-root", Path: "fresh.go", EntryKind: api.NavigationEntryKindFile, FileID: "fid-fresh"}}},
	}))

	checkPageOne := func(label string, database *db.Store, svc *transcript.Service, repo store.TranscriptRepository) {
		t.Helper()
		// Verify SQLite EXPLAIN QUERY PLAN for a miss uses idx_messages_worker_job_ord (no full session scan).
		planRows, err := database.QueryContext(ctx, `EXPLAIN QUERY PLAN
SELECT id FROM messages
WHERE session_id = ?
  AND worker_job_id = ?
  AND worker_summary_json IS NOT NULL
  AND worker_summary_json != ''
ORDER BY ord DESC, seq DESC, id DESC
LIMIT 1`, sess.ID, "job-missing")
		testutil.FailErr(t, label+" explain query plan", err)
		var plans []string
		for planRows.Next() {
			var id, parent, notused int
			var detail string
			testutil.FailErr(t, label+" scan plan", planRows.Scan(&id, &parent, &notused, &detail))
			plans = append(plans, detail)
		}
		testutil.FailErr(t, label+" close plan", planRows.Close())
		planText := strings.Join(plans, " | ")
		t.Logf("%s EXPLAIN QUERY PLAN (miss): %s", label, planText)
		if !strings.Contains(planText, "idx_messages_worker_job_ord") {
			t.Fatalf("%s miss query plan did not use idx_messages_worker_job_ord: %s", label, planText)
		}
		if _, found, err := store.LatestWorkerSummary(ctx, database, sess.ID, "job-missing"); err != nil || found {
			t.Fatalf("%s LatestWorkerSummary(miss) = (found=%v, err=%v), want (false, nil)", label, found, err)
		}
		// Verify shared bounded latest-summary lookup directly decodes paired SourceContext via messageFromRow.
		latestProj, ok, err := store.LatestWorkerSummary(ctx, database, sess.ID, "job-cross-page")
		testutil.FailErr(t, label+" LatestWorkerSummary", err)
		if !ok || latestProj.Summary == nil || latestProj.Summary.Status != api.WorkerSummaryStatusComplete ||
			latestProj.SourceContext == nil || len(latestProj.SourceContext.Locations) != 1 || latestProj.SourceContext.Locations[0].RootID != "fresh-root" {
			t.Fatalf("%s LatestWorkerSummary = (%+v, %v), want complete with fresh-root location", label, latestProj, ok)
		}
		// Read Page 2 (filler + newer complete summary), then Page 1 (dispatch + earlier held summary).
		page2, err := svc.GetTranscriptPage(ctx, sess.ID, api.TranscriptPageQuery{Limit: 2})
		testutil.FailErr(t, label+" read page 2", err)
		if len(page2.Messages) != 2 || page2.BeforeCursor == "" {
			t.Fatalf("%s expected separated page 2 with before cursor: %+v", label, page2)
		}
		beforePage2 := page2.Messages[0].Ord
		page1, err := svc.GetTranscriptPage(ctx, sess.ID, api.TranscriptPageQuery{Limit: 3, Before: &beforePage2})
		testutil.FailErr(t, label+" read page 1", err)
		if len(page1.Messages) != 3 || page1.Messages[1].Role != api.MessageRoleTool || page1.Messages[1].ToolResult == nil || page1.Messages[2].WorkerSummary == nil || page1.Messages[2].WorkerSummary.Status != api.WorkerSummaryStatusHeld {
			t.Fatalf("%s expected dispatch + earlier held summary on page 1: %+v", label, page1.Messages)
		}
		dispatch := page1.Messages[1]
		if dispatch.WorkerSummary == nil || dispatch.WorkerSummary.Status != api.WorkerSummaryStatusComplete {
			t.Fatalf("%s older in-page summary overwrote newer durable complete summary: %+v", label, dispatch.WorkerSummary)
		}
		if dispatch.SourceContext == nil || len(dispatch.SourceContext.Locations) != 1 || dispatch.SourceContext.Locations[0].RootID != "fresh-root" {
			t.Fatalf("%s dispatch SourceContext = %+v, want fresh-root location (not stale-root)", label, dispatch.SourceContext)
		}
		if dispatch.ToolResult.Action == nil || dispatch.ToolResult.Action.Preview == nil ||
			len(dispatch.ToolResult.Action.Preview.Lines) != 1 ||
			dispatch.ToolResult.Action.Preview.Lines[0].Text != "Finished cleanly" {
			t.Fatalf("%s dispatch card action preview mismatch: %+v", label, dispatch.ToolResult.Action)
		}
		// Stored dispatch row in SQLite must stay immutable.
		raw, err := repo.GetMessages(ctx, sess.ID)
		testutil.FailErr(t, label+" read raw messages", err)
		if raw[1].WorkerSummary != nil {
			t.Fatalf("%s persisted dispatch row mutated: %+v", label, raw[1])
		}
		// Verify lookup error propagation (must not silently swallow errors).
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := svc.GetTranscriptPage(canceled, sess.ID, api.TranscriptPageQuery{Limit: 3, Before: &beforePage2}); err == nil {
			t.Fatalf("%s expected error propagation on canceled context", label)
		}
	}

	checkPageOne("before-restart", db1, svc1, repos1.Transcript)
	testutil.FailErr(t, "close initial db", db1.Close())

	// Reopen SQLite from disk (restart) and verify newer cross-page summary still wins.
	db2, err := db.Open(dbPath)
	testutil.FailErr(t, "reopen db after restart", err)
	defer func() { _ = db2.Close() }()
	repos2 := store.NewSQL(db2)
	svc2 := transcript.New(repos2.Sessions, repos2.Transcript, repos2.Turns, repos2.People, nil)
	checkPageOne("after-restart", db2, svc2, repos2.Transcript)
}
