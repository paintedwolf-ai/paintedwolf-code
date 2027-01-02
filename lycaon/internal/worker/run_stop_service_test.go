package worker

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/session/workerresults"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type allowAllWorkflowRuns struct{}

func (allowAllWorkflowRuns) AssertRunnable(context.Context, string) error { return nil }

func (allowAllWorkflowRuns) AssertWorkerTask(context.Context, *api.WorkerTask) error { return nil }

func TestRunStopServiceCancelProjectsWorkerCard(t *testing.T) {
	ctx := context.Background()
	database := testdbfixture.Open(t, "run_stop_cancel.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	repos := store.NewSQL(database)
	mgr := session.NewHost(repos, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	runID := uuid.NewString()
	jobID := uuid.NewString()
	queue := newTestQueueOnDatabase(database, 2)
	testdbseed.InsertWorkflowRun(t, database, runID, sess.ID, testdbseed.DefaultProjectID)
	queue.SetWorkflowDomains(&WorkflowDomains{Runs: allowAllWorkflowRuns{}, Tasks: allowAllWorkflowRuns{}})
	_, err = queue.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{
		Prompt:          "fixture",
		Brief:           "fixture",
		ID:              jobID,
		ParentSessionID: sess.ID,
		ProjectID:       testdbseed.DefaultProjectID,
		WorkflowRunID:   runID,
		AgentType:       "implementer",
		Status:          api.WorkerStatusPending,
	})
	testutil.FailErr(t, "enqueue", err)
	requested, err := queue.RequestCancellation(ctx, jobID, workerrecords.NewStop(workerrecords.StopByPerson, ""))
	testutil.FailErr(t, "request cancellation", err)
	if !requested {
		t.Fatal("cancellation request rejected")
	}

	canonicalID := uuid.NewString()
	enqueue := `{"job_id":"` + jobID + `","status":"enqueued"}`
	testutil.FailErr(t, "seed canonical row", repos.Transcript.AppendMessages(ctx, sess.ID, api.Message{
		ID:         canonicalID,
		Role:       api.MessageRoleTool,
		Content:    enqueue,
		ToolResult: &api.ToolResult{Tool: "task", Content: enqueue, Dispatch: &api.WorkerDispatch{WorkerID: jobID}},
	}))

	svc := &RunStopService{Queue: queue, Tasks: queue.reads, Holds: mgr.Workers.Cards, Cancellations: mgr.Workers.Cancellations}
	testutil.FailErr(t, "cancel workers by run", svc.CancelWorkersByRunID(ctx, runID, "workflow stopped"))

	msgs, err := repos.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "get messages", err)
	if len(msgs) != 2 {
		t.Fatalf("message count = %d want 2 (immutable dispatch + append-only completion)", len(msgs))
	}
	if msgs[0].ID != canonicalID || msgs[0].Content != enqueue || msgs[0].WorkerSummary != nil {
		t.Fatalf("canonical dispatch row mutated: %+v", msgs[0])
	}
	if msgs[1].WorkerID != jobID || msgs[1].WorkerSummary == nil || msgs[1].WorkerSummary.Status != api.WorkerSummaryStatusCanceled {
		t.Fatalf("append-only completion status = %+v want canceled for %s", msgs[1].WorkerSummary, jobID)
	}
	page, err := transcript.New(repos.Sessions, repos.Transcript, repos.Turns, repos.People, mgr.Workspace).GetTranscriptPage(ctx, sess.ID, api.TranscriptPageQuery{Limit: 10})
	testutil.FailErr(t, "get transcript page", err)
	if len(page.Messages) != 2 || page.Messages[0].ID != canonicalID || page.Messages[0].WorkerSummary == nil || page.Messages[0].WorkerSummary.Status != api.WorkerSummaryStatusCanceled {
		t.Fatalf("projected canonical card = %+v want canceled", page.Messages)
	}
	got, ok := queue.reads.Get(jobID)
	if !ok || got.Status != api.WorkerStatusCanceled || got.Result == nil {
		t.Fatalf("queue status = %+v want canceled", got)
	}
}

// poisonRunStopSession records settlements and rejects one job.
type poisonRunStopSession struct {
	failJobID string
	canceled  []string
	held      []string
}

func (p *poisonRunStopSession) Append(_ context.Context, _ string, in workeroutcomes.CancellationInput) error {
	if in.JobID == p.failJobID {
		return errors.New("poison append")
	}
	p.canceled = append(p.canceled, in.JobID)
	return nil
}

func (p *poisonRunStopSession) Hold(_ context.Context, _ string, in workerresults.HoldInput) error {
	if in.JobID == p.failJobID {
		return errors.New("poison append")
	}
	p.held = append(p.held, in.JobID)
	return nil
}

func TestRunStopServiceCancelSettlesRemainingTasksPastPoisonTask(t *testing.T) {
	ctx := context.Background()
	runID := uuid.NewString()
	poisonID := uuid.NewString()
	victimID := uuid.NewString()
	queue := newTestQueue(t, 2, testdbseed.DefaultProjectID)
	testdbseed.InsertWorkflowRun(t, queue.store.db, runID, "parent", testdbseed.DefaultProjectID)
	queue.SetWorkflowDomains(&WorkflowDomains{Runs: allowAllWorkflowRuns{}, Tasks: allowAllWorkflowRuns{}})
	for _, jobID := range []string{poisonID, victimID} {
		_, err := queue.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{
			Prompt:          "fixture",
			Brief:           "fixture",
			ID:              jobID,
			ParentSessionID: "parent",
			ProjectID:       testdbseed.DefaultProjectID,
			WorkflowRunID:   runID,
			AgentType:       "implementer",
			Status:          api.WorkerStatusPending,
		})
		testutil.FailErr(t, "enqueue", err)
	}

	sessions := &poisonRunStopSession{failJobID: poisonID}
	svc := &RunStopService{Queue: queue, Tasks: queue.reads, Holds: sessions, Cancellations: sessions}
	err := svc.CancelWorkersByRunID(ctx, runID, "workflow stopped")
	if err == nil {
		t.Fatal("cancel workers by run: want joined poison error, got nil")
	}
	for _, jobID := range []string{poisonID, victimID} {
		got, ok := queue.reads.Get(jobID)
		if !ok || got.Status != api.WorkerStatusCanceled {
			t.Fatalf("job %s queue status = %+v want canceled despite poison task", jobID, got)
		}
	}
	if len(sessions.canceled) != 1 || sessions.canceled[0] != victimID {
		t.Fatalf("settled jobs = %v want [%s]", sessions.canceled, victimID)
	}
}

func TestReportOfHeldWorkersContinuesPastPoisonTask(t *testing.T) {
	ctx := context.Background()
	runID := uuid.NewString()
	poisonID := uuid.NewString()
	victimID := uuid.NewString()
	queue := newTestQueue(t, 2, testdbseed.DefaultProjectID)
	testdbseed.InsertWorkflowRun(t, queue.store.db, runID, "parent", testdbseed.DefaultProjectID)
	queue.SetWorkflowDomains(&WorkflowDomains{Runs: allowAllWorkflowRuns{}, Tasks: allowAllWorkflowRuns{}})
	for _, jobID := range []string{poisonID, victimID} {
		_, err := queue.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{
			Prompt:          "fixture",
			Brief:           "fixture",
			ID:              jobID,
			ParentSessionID: "parent",
			ProjectID:       testdbseed.DefaultProjectID,
			WorkflowRunID:   runID,
			AgentType:       "implementer",
			Status:          api.WorkerStatusHeld,
			HoldReason:      string(workerstate.HeldByPause),
		})
		testutil.FailErr(t, "enqueue", err)
	}

	sessions := &poisonRunStopSession{failJobID: poisonID}
	svc := &RunStopService{Queue: queue, Tasks: queue.reads, Holds: sessions, Cancellations: sessions}
	err := svc.ReportWorkersHeldByPause(ctx, runID, "hold:run:"+runID+":rev:1")
	if err == nil {
		t.Fatal("report held workers: want joined poison error, got nil")
	}
	for _, jobID := range []string{poisonID, victimID} {
		got, ok := queue.reads.Get(jobID)
		if !ok || got.Status != api.WorkerStatusHeld {
			t.Fatalf("job %s queue status = %+v want held despite poison task", jobID, got)
		}
	}
	if len(sessions.held) != 1 || sessions.held[0] != victimID {
		t.Fatalf("held jobs = %v want [%s]", sessions.held, victimID)
	}
}

func TestReportOfHeldWorkersPatchesCanonicalWorkerRow(t *testing.T) {
	ctx := context.Background()
	database := testdbfixture.Open(t, "run_stop_hold.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	repos := store.NewSQL(database)
	mgr := session.NewHost(repos, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	runID := uuid.NewString()
	jobID := uuid.NewString()
	queue := newTestQueueOnDatabase(database, 2)
	testdbseed.InsertWorkflowRun(t, database, runID, sess.ID, testdbseed.DefaultProjectID)
	queue.SetWorkflowDomains(&WorkflowDomains{Runs: allowAllWorkflowRuns{}, Tasks: allowAllWorkflowRuns{}})
	_, err = queue.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{
		Prompt:          "fixture",
		Brief:           "fixture",
		ID:              jobID,
		ParentSessionID: sess.ID,
		ProjectID:       testdbseed.DefaultProjectID,
		WorkflowRunID:   runID,
		AgentType:       "implementer",
		Status:          api.WorkerStatusHeld,
		HoldReason:      string(workerstate.HeldByPause),
	})
	testutil.FailErr(t, "enqueue", err)

	canonicalID := uuid.NewString()
	enqueue := `{"job_id":"` + jobID + `","status":"enqueued"}`
	testutil.FailErr(t, "seed canonical row", repos.Transcript.AppendMessages(ctx, sess.ID, api.Message{
		ID:         canonicalID,
		Role:       api.MessageRoleTool,
		Content:    enqueue,
		ToolResult: &api.ToolResult{Tool: "task", Content: enqueue, Dispatch: &api.WorkerDispatch{WorkerID: jobID}},
	}))

	svc := &RunStopService{Queue: queue, Tasks: queue.reads, Holds: mgr.Workers.Cards, Cancellations: mgr.Workers.Cancellations}
	testutil.FailErr(t, "report held workers", svc.ReportWorkersHeldByPause(ctx, runID, "hold:run:"+runID+":rev:1"))

	msgs, err := repos.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "get messages", err)
	if len(msgs) != 2 {
		t.Fatalf("message count = %d want 2 (immutable dispatch + append-only hold)", len(msgs))
	}
	if msgs[0].ID != canonicalID || msgs[0].Content != enqueue || msgs[0].WorkerSummary != nil {
		t.Fatalf("canonical dispatch row mutated: %+v", msgs[0])
	}
	if msgs[1].WorkerID != jobID || msgs[1].WorkerSummary == nil || msgs[1].WorkerSummary.Status != api.WorkerSummaryStatusHeld {
		t.Fatalf("append-only hold status = %+v want held for %s", msgs[1].WorkerSummary, jobID)
	}
	page, err := transcript.New(repos.Sessions, repos.Transcript, repos.Turns, repos.People, mgr.Workspace).GetTranscriptPage(ctx, sess.ID, api.TranscriptPageQuery{Limit: 10})
	testutil.FailErr(t, "get transcript page", err)
	if len(page.Messages) != 2 || page.Messages[0].ID != canonicalID || page.Messages[0].WorkerSummary == nil || page.Messages[0].WorkerSummary.Status != api.WorkerSummaryStatusHeld {
		t.Fatalf("projected canonical card = %+v want held", page.Messages)
	}
	got, ok := queue.reads.Get(jobID)
	if !ok || got.Status != api.WorkerStatusHeld {
		t.Fatalf("queue status = %+v want held", got)
	}
}

// closeFirstHandle runs onBegin once, before the next transaction.
type closeFirstHandle struct {
	db.Handle
	onBegin func()
}

func (h *closeFirstHandle) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	if onBegin := h.onBegin; onBegin != nil {
		h.onBegin = nil
		onBegin()
	}
	return h.Handle.BeginTx(ctx, opts)
}

func TestWithdrawingAPlannedWorkerSomebodyJustClosedIsDone(t *testing.T) {
	database := testdbfixture.Open(t, "run_stop_closed.db")
	testdbseed.InsertWorkflowRun(t, database, "run-stop-1", "coord-1", testdbseed.DefaultProjectID)
	records := workerrecords.New(database)
	actor := workerrecords.Actor{SessionID: "coord-1", Role: workerrecords.RoleCoordinator, PrincipalID: "coord-1"}
	planned, err := records.CreateWorker(t.Context(), actor, workerrecords.Op{ID: "op-planned"}, workerrecords.WorkerSpec{
		Name: "planned", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, Charter: api.WorkerTaskCharter{Goal: "todo"}, WorkflowRunID: "run-stop-1", WorkflowWorkID: "leg",
	})
	testutil.FailErr(t, "create planned worker", err)

	svc := &RunStopService{Records: workerrecords.New(&closeFirstHandle{Handle: database, onBegin: func() {
		_, err := records.Close(t.Context(), actor, workerrecords.Op{ID: "op-person"}, planned.WorkerID, "not needed")
		testutil.FailErr(t, "close by a person", err)
	}})}
	testutil.FailErr(t, "withdraw planned workers", svc.WithdrawPlannedWorkersByRunID(t.Context(), "run-stop-1"))
	closed, err := records.Worker(t.Context(), actor, planned.WorkerID)
	testutil.FailErr(t, "load worker", err)
	if closed.ClosedReason != "not needed" {
		t.Fatalf("closed worker = %+v want the person's reason", closed)
	}
}

func TestRunStopServiceWithdrawsUnstartedRunWorkersAndKeepsStarted(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "run_stop.db")
	testdbseed.InsertWorkflowRun(t, sqlDB, "run-stop-1", "coord-1", testdbseed.DefaultProjectID)
	records := workerrecords.New(sqlDB)
	actor := workerrecords.Actor{SessionID: "coord-1", Role: workerrecords.RoleCoordinator, PrincipalID: "coord-1"}

	unstarted, err := records.CreateWorker(t.Context(), actor, workerrecords.Op{ID: "op-unstarted"}, workerrecords.WorkerSpec{
		Name: "planned-idle", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, Charter: api.WorkerTaskCharter{Goal: "todo"}, WorkflowRunID: "run-stop-1", WorkflowWorkID: "leg-idle",
	})
	testutil.FailErr(t, "create unstarted worker", err)

	started, err := records.CreateWorker(t.Context(), actor, workerrecords.Op{ID: "op-started"}, workerrecords.WorkerSpec{
		Name: "planned-busy", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, Charter: api.WorkerTaskCharter{Goal: "running"}, WorkflowRunID: "run-stop-1", WorkflowWorkID: "leg-busy",
	})
	testutil.FailErr(t, "create started worker", err)
	_, err = sqlDB.ExecContext(t.Context(), `
		INSERT INTO worker_jobs (id, project_id, parent_session_id, agent_type, status, prompt, brief, created_at)
		VALUES ('job-busy-1', ?, 'coord-1', 'implementer', 'running', 'p', 'b', '2026-01-01T00:00:00Z')
	`, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "insert started job", err)
	_, err = records.AdmitRound(t.Context(), actor, workerrecords.Op{ID: "op-round"}, started.WorkerID, workerrecords.RoundSpec{
		JobID: "job-busy-1", ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit round", err)

	svc := &RunStopService{Records: records}
	testutil.FailErr(t, "empty run id", svc.WithdrawPlannedWorkersByRunID(t.Context(), " "))
	testutil.FailErr(t, "withdraw planned workers by run", svc.WithdrawPlannedWorkersByRunID(t.Context(), "run-stop-1"))
	wIdle, err := records.Worker(t.Context(), actor, unstarted.WorkerID)
	testutil.FailErr(t, "load idle worker", err)
	if wIdle.ClosedReason != "withdrawn" || wIdle.ClosedAt == "" {
		t.Fatalf("unstarted worker not withdrawn: %+v", wIdle)
	}
	wBusy, err := records.Worker(t.Context(), actor, started.WorkerID)
	testutil.FailErr(t, "load busy worker", err)
	if wBusy.ClosedAt != "" {
		t.Fatalf("started worker closed during withdraw: %+v", wBusy)
	}
}
