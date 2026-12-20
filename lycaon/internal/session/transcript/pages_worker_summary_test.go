package transcript_test

import (
	"path/filepath"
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
	svc1 := transcript.New(repos1.Sessions, repos1.Transcript, repos1.Turns, nil, nil)

	sess, err := repos1.Sessions.Create(ctx, api.CreateSessionRequest{
		ProviderID: "fixture",
		Model:      "large",
		Posture:    api.SessionPostureBuild,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	// Page 1: dispatch assistant+tool pair.
	cards := workerresults.NewCards(repos1.Transcript, svc1, nil, nil)
	testutil.FailErr(t, "ensure dispatch", cards.Ensure(ctx, sess.ID, workerresults.WorkerDispatchRowInput{
		JobID:          "job-cross-page",
		AgentType:      "implementer",
		ChildSessionID: "child-cross-page",
		ToolCallID:     "call-cross-page",
	}))

	// Separate pages with intervening messages, then append an earlier held summary
	// with SourceContext followed by a newer complete summary with nil SourceContext.
	testutil.FailErr(t, "append filler", svc1.Append(ctx, sess.ID,
		api.Message{ID: "filler-1", Role: api.MessageRoleUser, Content: "Checking status"},
		api.Message{ID: "filler-2", Role: api.MessageRoleAssistant, Content: "Still running."},
	))
	heldEnv := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
		Worker:         "fixer",
		JobID:          "job-cross-page",
		ChildSessionID: "child-cross-page",
		AgentType:      "implementer",
		State:          string(api.WorkerSummaryStatusHeld),
		Summary:        "Paused mid-round",
	})
	testutil.FailErr(t, "project held", cards.Project(ctx, sess.ID, "job-cross-page", &api.WorkerSummaryMeta{
		WorkerID:       "job-cross-page",
		ChildSessionID: "child-cross-page",
		WorkerName:     "fixer",
		AgentType:      "implementer",
		ResultHandle:   "r-cp-1",
		Round:          1,
		Status:         api.WorkerSummaryStatusHeld,
		Envelope:       heldEnv,
		SourceContext:  &api.SourceContext{PrimaryRootID: "stale-root"},
	}))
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
	}))

	checkPageOne := func(label string, svc *transcript.Service, repo store.TranscriptRepository) {
		t.Helper()
		// Read latest page (completion rows) with limit=2, then walk backward by Ord
		// so the dispatch tool row and the completion rows sit on separate pages.
		latest, err := svc.GetTranscriptPage(ctx, sess.ID, api.TranscriptPageQuery{Limit: 2})
		testutil.FailErr(t, label+" read latest page", err)
		if len(latest.Messages) == 0 || latest.BeforeCursor == "" {
			t.Fatalf("%s expected separated latest page with before cursor: %+v", label, latest)
		}
		beforeLatest := latest.Messages[0].Ord
		older, err := svc.GetTranscriptPage(ctx, sess.ID, api.TranscriptPageQuery{Limit: 2, Before: &beforeLatest})
		testutil.FailErr(t, label+" read middle page", err)
		if len(older.Messages) == 0 || older.BeforeCursor == "" {
			t.Fatalf("%s expected middle page with before cursor: %+v", label, older)
		}
		beforeOlder := older.Messages[0].Ord
		first, err := svc.GetTranscriptPage(ctx, sess.ID, api.TranscriptPageQuery{Limit: 2, Before: &beforeOlder})
		testutil.FailErr(t, label+" read dispatch page", err)
		if len(first.Messages) != 2 || first.Messages[1].Role != api.MessageRoleTool || first.Messages[1].ToolResult == nil {
			t.Fatalf("%s unexpected dispatch page: %+v", label, first.Messages)
		}
		dispatch := first.Messages[1]
		if dispatch.WorkerSummary == nil || dispatch.WorkerSummary.Status != api.WorkerSummaryStatusComplete {
			t.Fatalf("%s dispatch card did not receive cross-page complete WorkerSummary: %+v", label, dispatch.WorkerSummary)
		}
		if dispatch.SourceContext != nil {
			t.Fatalf("%s stale SourceContext leaked onto dispatch card: %+v", label, dispatch.SourceContext)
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
	}

	checkPageOne("before-restart", svc1, repos1.Transcript)
	testutil.FailErr(t, "close initial db", db1.Close())

	// Reopen SQLite from disk (restart) and verify cross-page projection survives.
	db2, err := db.Open(dbPath)
	testutil.FailErr(t, "reopen db after restart", err)
	defer func() { _ = db2.Close() }()
	repos2 := store.NewSQL(db2)
	svc2 := transcript.New(repos2.Sessions, repos2.Transcript, repos2.Turns, nil, nil)
	checkPageOne("after-restart", svc2, repos2.Transcript)
}
