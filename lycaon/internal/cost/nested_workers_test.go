package cost

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSessionCostIncludesNestedWorkerDescendants(t *testing.T) {
	tracker, database := newTestTracker(t, nil)
	testdbseed.InsertSession(t, database, "root", "p")
	_, err := database.ExecContext(t.Context(), `
INSERT INTO sessions(id,project_id,owner_person_id,parent_session_id,root_session_id,title,posture,status,created_at,activity_at,updated_at,mode)
VALUES
 ('w1','p',(SELECT id FROM people WHERE role = 'owner'),'root','root','Worker 1','build','idle','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z',NULL),
 ('w2','p',(SELECT id FROM people WHERE role = 'owner'),'w1','root','Worker 2','build','idle','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z',NULL),
 ('w3','p',(SELECT id FROM people WHERE role = 'owner'),'w2','root','Worker 3','build','idle','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z',NULL)`)
	testutil.FailErr(t, "seed nested workers", err)

	rootCost := int64(100_000)
	w1Cost := int64(200_000)
	w2Cost := int64(400_000)
	w3Cost := int64(800_000)
	testutil.FailErr(t, "record root", tracker.RecordUsage(t.Context(), UsageEvent{
		ID: "c-root", ProjectID: "p", SessionID: "root", Caller: CallerCoordinator,
		PromptTokens: 10, CompletionTokens: 5, EstimatedNanoUSD: &rootCost,
	}))
	testutil.FailErr(t, "record w1", tracker.RecordUsage(t.Context(), UsageEvent{
		ID: "c-w1", ProjectID: "p", SessionID: "w1", ParentSessionID: "root", Caller: CallerWorker,
		PromptTokens: 20, CompletionTokens: 10, EstimatedNanoUSD: &w1Cost,
	}))
	testutil.FailErr(t, "record w2", tracker.RecordUsage(t.Context(), UsageEvent{
		ID: "c-w2", ProjectID: "p", SessionID: "w2", ParentSessionID: "w1", Caller: CallerWorker,
		PromptTokens: 40, CompletionTokens: 20, EstimatedNanoUSD: &w2Cost,
	}))
	testutil.FailErr(t, "record w3", tracker.RecordUsage(t.Context(), UsageEvent{
		ID: "c-w3", ProjectID: "p", SessionID: "w3", ParentSessionID: "w2", Caller: CallerWorker,
		PromptTokens: 80, CompletionTokens: 40, EstimatedNanoUSD: &w3Cost,
	}))

	wantTotalNano := rootCost + w1Cost + w2Cost + w3Cost
	wantWorkerNano := w1Cost + w2Cost + w3Cost
	wantPrompt := 10 + 20 + 40 + 80
	wantCompletion := 5 + 10 + 20 + 40

	summary, err := tracker.Summary(t.Context(), api.CostScopeSession, "root", "p")
	testutil.FailErr(t, "session summary", err)
	if summary.EstimatedNanoUsd != wantTotalNano || summary.TokenTotals.Prompt != wantPrompt || summary.TokenTotals.Completion != wantCompletion {
		t.Fatalf("session summary = %+v, want nano=%d prompt=%d completion=%d", summary, wantTotalNano, wantPrompt, wantCompletion)
	}
	if summary.Workers.TaskCount != 3 || summary.Workers.EstimatedNanoUsd != wantWorkerNano {
		t.Fatalf("session workers = %+v, want tasks=3 nano=%d", summary.Workers, wantWorkerNano)
	}

	report, err := tracker.ProjectReport(t.Context(), "p", ReportQuery{})
	testutil.FailErr(t, "project report", err)
	if len(report.Sessions) != 1 || report.Sessions[0].Session.ID != "root" {
		t.Fatalf("report sessions = %+v, want [root]", report.Sessions)
	}
	if report.Sessions[0].Cost.EstimatedNanoUsd != wantTotalNano || report.Sessions[0].Cost.Workers.TaskCount != 3 {
		t.Fatalf("report root cost = %+v, want nano=%d workerTasks=3", report.Sessions[0].Cost, wantTotalNano)
	}
	if report.WorkerTaskCount != 3 {
		t.Fatalf("report WorkerTaskCount = %d, want 3", report.WorkerTaskCount)
	}
	if report.RetiredSessions.EstimatedNanoUsd != 0 || report.RetiredSessions.TokenTotals.Prompt != 0 || report.RetiredSessions.TokenTotals.Completion != 0 {
		t.Fatalf("nested workers fell into retired sessions: %+v", report.RetiredSessions)
	}
}
