package api

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testtool"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type workerHistoryTestEnv struct {
	srv       *Server
	sqlDB     *db.Store
	store     *store.Repositories
	projects  *project.SQLRegistry
	queue     *worker.SQLQueue
	records   *workerrecords.Store
	projectID string
	sessionID string
	childID   string
}

func newWorkerHistoryTestEnv(t *testing.T) *workerHistoryTestEnv {
	t.Helper()
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "worker-history.db")
	st := store.NewSQL(sqlDB)
	projReg := project.NewSQLRegistry(sqlDB)
	queue := worker.NewSQLServices(sqlDB, 1).Queue
	records := workerrecords.New(sqlDB)

	reg := toolstest.NewRegistry()
	mock := llm.NewMockProvider(testMockConfig(t))
	mgr := session.NewHost(st, session.Models{
		Client: mock,
		Limits: settings.DefaultSessionLimits(),
	}, reg)
	mgr.SetDataDir(t.TempDir())
	mgr.SetProjectRegistry(projReg)
	mgr.Coordinator.Guards.SetToolMetadata(testtool.RegistryInvoker{Registry: reg})
	wireTestBindingRegistry(t)
	testutil.FailErr(t, "install anchor registry", mgr.Coordinator.Guidance.InstallAnchorRegistry())

	rootDir := resolveTestPath(t, t.TempDir())
	proj, err := projReg.Create(ctx, project.CreateParams{
		Roots: []project.AttachRootParams{{Path: rootDir, IsPrimary: ptrBoolForTest(true)}},
	})
	testutil.FailErr(t, "create project", err)
	sess, err := st.Sessions.Create(ctx, wire.CreateSessionRequest{}, proj.ID)
	testutil.FailErr(t, "create session", err)
	child, err := st.Sessions.CreateChild(ctx, sess, wire.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create child session", err)

	srv := newServerForTest(t, Dependencies{
		Core: CoreDependencies{
			Database: sqlDB,
			Store:    st,
			Projects: projReg,
			Sessions: mgr,
		},
		Workflow: WorkflowDependencies{
			Workers:      queue,
			WorkerCancel: &worker.CancelService{Queue: queue},
		},
	})

	return &workerHistoryTestEnv{
		srv:       srv,
		sqlDB:     sqlDB,
		store:     st,
		projects:  projReg,
		queue:     queue,
		records:   records,
		projectID: proj.ID,
		sessionID: sess.ID,
		childID:   child.ID,
	}
}

func (e *workerHistoryTestEnv) getHistory(t *testing.T, query url.Values) (*httptest.ResponseRecorder, wire.WorkerHistoryResponse) {
	t.Helper()
	req := newAuthedRequest(http.MethodGet, "/v1/workers/history?"+query.Encode(), nil)
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	var out wire.WorkerHistoryResponse
	if rec.Code == http.StatusOK {
		testutil.FailErr(t, "decode history response", json.Unmarshal(rec.Body.Bytes(), &out))
	}
	return rec, out
}

func TestGetWorkerHistoryValidatesQueryAndScope(t *testing.T) {
	env := newWorkerHistoryTestEnv(t)
	otherSession := uuid.NewString()

	cases := []struct {
		name string
		q    url.Values
		code int
	}{
		{
			name: "missing session_id",
			q:    url.Values{"project_id": {env.projectID}, "worker": {"scout"}},
			code: http.StatusBadRequest,
		},
		{
			name: "invalid session_id uuid",
			q:    url.Values{"project_id": {env.projectID}, "session_id": {"not-a-uuid"}, "worker": {"scout"}},
			code: http.StatusBadRequest,
		},
		{
			name: "missing worker",
			q:    url.Values{"project_id": {env.projectID}, "session_id": {env.sessionID}},
			code: http.StatusBadRequest,
		},
		{
			name: "non-positive before",
			q:    url.Values{"project_id": {env.projectID}, "session_id": {env.sessionID}, "worker": {"scout"}, "before": {"0"}},
			code: http.StatusBadRequest,
		},
		{
			name: "foreign before cursor",
			q:    url.Values{"project_id": {env.projectID}, "session_id": {env.sessionID}, "worker": {"scout"}, "before": {"not-a-cursor"}},
			code: http.StatusBadRequest,
		},
		{
			name: "limit above max",
			q:    url.Values{"project_id": {env.projectID}, "session_id": {env.sessionID}, "worker": {"scout"}, "limit": {"101"}},
			code: http.StatusBadRequest,
		},
		{
			name: "session not found",
			q:    url.Values{"project_id": {env.projectID}, "session_id": {otherSession}, "worker": {"scout"}},
			code: http.StatusNotFound,
		},
		{
			name: "unknown worker",
			q:    url.Values{"project_id": {env.projectID}, "session_id": {env.sessionID}, "worker": {"missing"}},
			code: http.StatusNotFound,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec, _ := env.getHistory(t, tc.q)
			if rec.Code != tc.code {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.code, rec.Body.String())
			}
		})
	}
}

func TestGetWorkerHistoryProjectsRoundsMessagesAndPreservesUnread(t *testing.T) {
	ctx := t.Context()
	env := newWorkerHistoryTestEnv(t)
	coord := workerrecords.Actor{SessionID: env.sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: env.sessionID}
	child := workerrecords.Actor{SessionID: env.childID, Role: workerrecords.RoleWorker, PrincipalID: env.childID}

	created, err := env.records.CreateWorker(ctx, coord, workerrecords.Op{ID: "op-create"}, workerrecords.WorkerSpec{
		Name:           "scout",
		AgentType:      "implementer",
		ScopeMode:      "write",
		Charter:        wire.WorkerTaskCharter{Goal: "Fix retry backoff"},
		ChildSessionID: env.childID,
	})
	testutil.FailErr(t, "create worker", err)

	enqueueTask := func(jobID string, status wire.WorkerStatus) {
		t.Helper()
		var res *wire.WorkerResult
		if status == wire.WorkerStatusComplete {
			res = &wire.WorkerResult{
				Status:           "complete",
				CompletionReport: &wire.WorkerCompletionReport{LegStatus: "complete"},
			}
		}
		_, err := env.queue.Enqueue(ctx, wire.WorkerTask{
			ID:              jobID,
			ProjectID:       env.projectID,
			ParentSessionID: env.sessionID,
			ChildSessionID:  env.childID,
			AgentType:       "implementer",
			Status:          status,
			ExecutionTarget: wire.ExecutionTargetLocal,
			Prompt:          "work " + jobID,
			Brief:           "Fix retry backoff",
			Result:          res,
		})
		testutil.FailErr(t, "enqueue "+jobID, err)
	}

	settleRound := func(jobID, resultID, checkpointID string) {
		t.Helper()
		now := timelayout.Format(time.Now().UTC())
		_, err := env.sqlDB.ExecContext(ctx, `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, ?, 'complete', ?)`, resultID, jobID, now)
		testutil.FailErr(t, "insert result "+resultID, err)
		_, err = db.New(env.sqlDB).SettleWorkerRoundByJob(ctx, db.SettleWorkerRoundByJobParams{
			SettledAt:    db.NullString(now),
			CheckpointID: checkpointID,
			JobID:        jobID,
		})
		testutil.FailErr(t, "settle "+jobID, err)
	}

	job1 := uuid.NewString()
	res1 := uuid.NewString()
	enqueueTask(job1, wire.WorkerStatusComplete)
	_, err = env.records.AdmitRound(ctx, coord, workerrecords.Op{ID: "admit-1"}, created.WorkerID, workerrecords.RoundSpec{
		JobID:           job1,
		ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit round 1", err)
	settleRound(job1, res1, "cp-1")
	_, err = env.records.SetChange(ctx, coord, workerrecords.Op{ID: "shelve-1"}, res1, workerrecords.Change{
		State:        workerrecords.ChangeShelved,
		ShelveReason: "defer until API freeze",
	})
	testutil.FailErr(t, "shelve round 1", err)

	job2 := uuid.NewString()
	res2 := uuid.NewString()
	enqueueTask(job2, wire.WorkerStatusComplete)
	started2, err := env.records.AdmitRound(ctx, coord, workerrecords.Op{ID: "start-2"}, created.WorkerID, workerrecords.RoundSpec{
		JobID:           job2,
		StartedBy:       wire.WorkerRoundStartedByInstruction,
		ExecutionTarget: "local",
		Instruction:     "Add jitter to the retry timer",
	})
	testutil.FailErr(t, "start round 2", err)
	notApplied, err := env.records.AppendMessage(ctx, coord, workerrecords.Op{ID: "msg-late"}, created.WorkerID, workerrecords.MessageSpec{
		Body: "Late note arriving as round 2 settled",
	})
	testutil.FailErr(t, "append late instruction", err)
	settleRound(job2, res2, "")

	job3 := uuid.NewString()
	enqueueTask(job3, wire.WorkerStatusRunning)
	started3, err := env.records.AdmitRound(ctx, coord, workerrecords.Op{ID: "start-3"}, created.WorkerID, workerrecords.RoundSpec{
		JobID:           job3,
		StartedBy:       wire.WorkerRoundStartedByInstruction,
		ExecutionTarget: "local",
		Instruction:     "Verify zero-duration floor",
		Goal:            "Fix retry backoff and its zero-duration floor",
	})
	testutil.FailErr(t, "start round 3", err)
	queued, err := env.records.AppendMessage(ctx, coord, workerrecords.Op{ID: "msg-queued"}, created.WorkerID, workerrecords.MessageSpec{
		Body: "Also check negative duration inputs",
	})
	testutil.FailErr(t, "append queued instruction", err)
	wmsg, err := env.records.AppendMessage(ctx, child, workerrecords.Op{ID: "msg-worker"}, created.WorkerID, workerrecords.MessageSpec{
		Body:       "Found negative duration input in caller test",
		NeedsReply: true,
	})
	testutil.FailErr(t, "append worker message", err)

	for _, target := range []string{"scout", created.WorkerID, job1} {
		rec, page := env.getHistory(t, url.Values{
			"project_id": {env.projectID},
			"session_id": {env.sessionID},
			"worker":     {target},
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("target %s status = %d: %s", target, rec.Code, rec.Body.String())
		}
		if page.WorkerID != created.WorkerID || page.Name != "scout" || len(page.Rounds) != 3 || len(page.Messages) != 5 {
			t.Fatalf("target %s history = %+v", target, page)
		}
		// Each round carries the brief it was admitted with; the record carries the standing one.
		if page.Brief != "Fix retry backoff and its zero-duration floor" ||
			page.Rounds[0].Brief != "Fix retry backoff" || page.Rounds[1].Brief != "Fix retry backoff" ||
			page.Rounds[2].Brief != "Fix retry backoff and its zero-duration floor" {
			t.Fatalf("target %s briefs: standing %q, rounds %q %q %q", target, page.Brief, page.Rounds[0].Brief, page.Rounds[1].Brief, page.Rounds[2].Brief)
		}
		if page.Rounds[0].ResultDisposition != wire.WorkerResultShelved || page.Rounds[0].ShelveReason != "defer until API freeze" {
			t.Fatalf("round 1 disposition = %+v", page.Rounds[0])
		}
		// Round 1 has shelved changes (not yet accounted) and round 3 is still running, so preview/promote/review/account are admitted (not reject/shelve).
		wantR1Ops := []wire.WorkerResultOperation{wire.WorkerResultOpPreview, wire.WorkerResultOpPromote, wire.WorkerResultOpReview, wire.WorkerResultOpAccount}
		if fmt.Sprint(page.Rounds[0].Operations) != fmt.Sprint(wantR1Ops) {
			t.Fatalf("round 1 operations = %v, want %v", page.Rounds[0].Operations, wantR1Ops)
		}
		if page.Rounds[1].ResultDisposition != wire.WorkerResultUnaccounted || page.Rounds[1].ResultHandle != res2 {
			t.Fatalf("round 2 disposition = %+v", page.Rounds[1])
		}
		wantR2Ops := []wire.WorkerResultOperation{wire.WorkerResultOpAccount}
		if fmt.Sprint(page.Rounds[1].Operations) != fmt.Sprint(wantR2Ops) {
			t.Fatalf("round 2 operations = %v, want %v", page.Rounds[1].Operations, wantR2Ops)
		}
		if len(page.Rounds[2].Operations) != 0 {
			t.Fatalf("unsettled round 3 operations = %v, want empty", page.Rounds[2].Operations)
		}
		if page.Messages[0].Seq != int(started2.InstructionSeq) || page.Messages[0].InstructionStatus != wire.WorkerInstructionStatusApplied {
			t.Fatalf("msg 0 = %+v", page.Messages[0])
		}
		if page.Messages[1].Seq != int(notApplied.Seq) || page.Messages[1].InstructionStatus != wire.WorkerInstructionStatusNotApplied {
			t.Fatalf("msg 1 = %+v", page.Messages[1])
		}
		if page.Messages[2].Seq != int(started3.InstructionSeq) || page.Messages[2].InstructionStatus != wire.WorkerInstructionStatusApplied {
			t.Fatalf("msg 2 = %+v", page.Messages[2])
		}
		if page.Messages[3].Seq != int(queued.Seq) || page.Messages[3].InstructionStatus != wire.WorkerInstructionStatusQueued {
			t.Fatalf("msg 3 = %+v", page.Messages[3])
		}
		if page.Messages[4].Seq != int(wmsg.Seq) || page.Messages[4].SenderRole != wire.WorkerMessageSenderWorker || page.Messages[4].Delivered {
			t.Fatalf("msg 4 = %+v", page.Messages[4])
		}
	}

	// Paging backwards by round and message cursor returns older entries only.
	recOlder, older := env.getHistory(t, url.Values{
		"project_id":   {env.projectID},
		"session_id":   {env.sessionID},
		"worker":       {"scout"},
		"before_round": {"3"},
		"before":       {fmt.Sprintf("%d", started3.InstructionSeq)},
	})
	if recOlder.Code != http.StatusOK || len(older.Rounds) != 2 || len(older.Messages) != 2 {
		t.Fatalf("paged history status=%d rounds=%d msgs=%d", recOlder.Code, len(older.Rounds), len(older.Messages))
	}

	// Viewing history from Den leaves coordinator unread state untouched.
	delivered, err := env.records.DeliveredThrough(ctx, coord, created.WorkerID, env.sessionID)
	testutil.FailErr(t, "delivered through", err)
	if delivered != 0 {
		t.Fatalf("GET /v1/workers/history advanced coordinator delivery watermark to %d", delivered)
	}
}

func TestListWorkersFamilyScopeAndRoundWorkerSummary(t *testing.T) {
	env := newWorkerHistoryTestEnv(t)
	ctx := t.Context()

	childSess, err := env.store.Sessions.Get(ctx, env.childID)
	testutil.FailErr(t, "get child session", err)
	grandchildSess, err := env.store.Sessions.CreateChild(ctx, childSess, wire.SpawnChildRequest{AgentType: "reviewer"})
	testutil.FailErr(t, "create grandchild session", err)
	otherSess, err := env.store.Sessions.Create(ctx, wire.CreateSessionRequest{}, env.projectID)
	testutil.FailErr(t, "create other session", err)

	coord := workerrecords.Actor{SessionID: env.sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: env.sessionID}
	created, err := env.records.CreateWorker(ctx, coord, workerrecords.Op{ID: "create-audit"}, workerrecords.WorkerSpec{
		Name:           "audit",
		AgentType:      "implementer",
		ScopeMode:      "write",
		Charter:        wire.WorkerTaskCharter{Goal: "Audit imports"},
		ChildSessionID: env.childID,
	})
	testutil.FailErr(t, "create parent worker record", err)

	job1 := uuid.NewString()
	job2 := uuid.NewString()
	grandchildJob := uuid.NewString()
	otherJob := uuid.NewString()

	base := time.Now().UTC().Add(-time.Minute)
	for _, task := range []wire.WorkerTask{
		{
			ID: job1, ProjectID: env.projectID, ParentSessionID: env.sessionID, ChildSessionID: env.childID,
			SourceToolCallID: "call-r1", AgentType: "implementer", Status: wire.WorkerStatusComplete,
			Prompt: "round 1", Brief: "Audit imports", ExecutionTarget: wire.ExecutionTargetLocal, CreatedAt: base,
		},
		{
			ID: job2, ProjectID: env.projectID, ParentSessionID: env.sessionID, ChildSessionID: env.childID,
			AgentType: "implementer", Status: wire.WorkerStatusComplete,
			Prompt: "round 2", Brief: "Audit imports", ExecutionTarget: wire.ExecutionTargetLocal, CreatedAt: base.Add(time.Second),
		},
		{
			ID: grandchildJob, ProjectID: env.projectID, ParentSessionID: env.childID, ChildSessionID: grandchildSess.ID,
			AgentType: "reviewer", Status: wire.WorkerStatusRunning,
			Prompt: "nested check", Brief: "Check nested imports", ExecutionTarget: wire.ExecutionTargetLocal, CreatedAt: base.Add(2 * time.Second),
		},
		{
			ID: otherJob, ProjectID: env.projectID, ParentSessionID: otherSess.ID,
			AgentType: "implementer", Status: wire.WorkerStatusRunning,
			Prompt: "unrelated", Brief: "Other chat", ExecutionTarget: wire.ExecutionTargetLocal, CreatedAt: base.Add(3 * time.Second),
		},
	} {
		_, err := env.queue.Enqueue(ctx, task)
		testutil.FailErr(t, "enqueue "+task.ID, err)
	}

	settleRound := func(jobID string) {
		t.Helper()
		now := timelayout.Format(time.Now().UTC())
		resID := uuid.NewString()
		_, err := env.sqlDB.ExecContext(ctx, `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, ?, 'complete', ?)`, resID, jobID, now)
		testutil.FailErr(t, "insert result "+resID, err)
		_, err = db.New(env.sqlDB).SettleWorkerRoundByJob(ctx, db.SettleWorkerRoundByJobParams{
			SettledAt: db.NullString(now),
			JobID:     jobID,
		})
		testutil.FailErr(t, "settle "+jobID, err)
	}

	_, err = env.records.AdmitRound(ctx, coord, workerrecords.Op{ID: "r1"}, created.WorkerID, workerrecords.RoundSpec{
		JobID: job1, ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit round 1", err)
	settleRound(job1)
	_, err = env.records.AdmitRound(ctx, coord, workerrecords.Op{ID: "r2"}, created.WorkerID, workerrecords.RoundSpec{
		JobID: job2, StartedBy: wire.WorkerRoundStartedByInstruction, ExecutionTarget: "local", Instruction: "Second pass",
	})
	testutil.FailErr(t, "start round 2", err)
	settleRound(job2)

	// Persist round 1 (by SourceToolCallID) and round 2 (by host "task:" call ID) worker summaries.
	testutil.FailErr(t, "append round summaries", env.store.Transcript.AppendMessages(ctx, env.sessionID,
		wire.Message{
			ID: uuid.NewString(), Role: wire.MessageRoleTool, Content: "round 1 envelope",
			ToolResult: &wire.ToolResult{Tool: "task", ToolCallID: "call-r1", Content: "round 1 envelope"},
			WorkerSummary: &wire.WorkerSummaryMeta{
				WorkerID: job1, ChildSessionID: env.childID, AgentType: "implementer",
				Status: wire.WorkerSummaryStatusComplete, Envelope: "Round 1 completed cleanly.",
				Grounding: &wire.CitationGrounding{Traced: true},
			},
			CreatedAt: base.Add(10 * time.Second),
		},
		wire.Message{
			ID: uuid.NewString(), Role: wire.MessageRoleTool, Content: "round 2 envelope",
			ToolResult: &wire.ToolResult{Tool: "task", ToolCallID: "task:" + job2, Content: "round 2 envelope"},
			WorkerSummary: &wire.WorkerSummaryMeta{
				WorkerID: job2, ChildSessionID: env.childID, AgentType: "implementer",
				Status: wire.WorkerSummaryStatusPartial, Envelope: "Round 2 host-pair summary.",
			},
			CreatedAt: base.Add(20 * time.Second),
		},
	))

	// Invalid scope rejected.
	reqBad := newAuthedRequest(http.MethodGet, "/v1/workers?project_id="+env.projectID+"&session_id="+env.sessionID+"&scope=bogus", nil)
	recBad := httptest.NewRecorder()
	env.srv.ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("invalid scope code = %d, want 400", recBad.Code)
	}

	// Family scope returns direct + grandchild (with parent_worker_name) and excludes unrelated chat.
	reqFam := newAuthedRequest(http.MethodGet, "/v1/workers?project_id="+env.projectID+"&session_id="+env.childID+"&scope=family", nil)
	recFam := httptest.NewRecorder()
	env.srv.ServeHTTP(recFam, reqFam)
	if recFam.Code != http.StatusOK {
		t.Fatalf("family list status = %d: %s", recFam.Code, recFam.Body.String())
	}
	var listResp wire.WorkerListResponse
	testutil.FailErr(t, "decode family list", json.Unmarshal(recFam.Body.Bytes(), &listResp))
	if len(listResp.Workers) != 3 {
		t.Fatalf("family workers count = %d, want 3: %+v", len(listResp.Workers), listResp.Workers)
	}
	byID := map[string]wire.WorkerTask{}
	for _, w := range listResp.Workers {
		byID[w.ID] = w
	}
	if byID[job1].ParentWorkerName != "" {
		t.Fatalf("direct worker parent_worker_name = %q, want empty", byID[job1].ParentWorkerName)
	}
	if byID[grandchildJob].ParentWorkerName != "audit" {
		t.Fatalf("grandchild parent_worker_name = %q, want audit", byID[grandchildJob].ParentWorkerName)
	}
	if _, leaked := byID[otherJob]; leaked {
		t.Fatalf("family list leaked unrelated session job %s", otherJob)
	}

	// Worker detail returns per-round worker_summary from persisted messages.
	recHist, hist := env.getHistory(t, url.Values{
		"project_id": {env.projectID},
		"session_id": {env.sessionID},
		"worker":     {"audit"},
	})
	if recHist.Code != http.StatusOK {
		t.Fatalf("history status = %d: %s", recHist.Code, recHist.Body.String())
	}
	if len(hist.Rounds) != 2 {
		t.Fatalf("rounds = %d, want 2", len(hist.Rounds))
	}
	if hist.Rounds[0].WorkerSummary == nil || hist.Rounds[0].WorkerSummary.Envelope != "Round 1 completed cleanly." || hist.Rounds[0].WorkerSummary.Grounding == nil || !hist.Rounds[0].WorkerSummary.Grounding.Traced {
		t.Fatalf("round 1 worker_summary = %+v", hist.Rounds[0].WorkerSummary)
	}
	if hist.Rounds[1].WorkerSummary == nil || hist.Rounds[1].WorkerSummary.Envelope != "Round 2 host-pair summary." || hist.Rounds[1].WorkerSummary.Status != wire.WorkerSummaryStatusPartial {
		t.Fatalf("round 2 worker_summary = %+v", hist.Rounds[1].WorkerSummary)
	}
}

// Invariants I12 & I27: wire projects started_by, next_round, next_refused, and
// results_ahead (including zero) faithfully from stored records, and settled
// round history stays true after the worker completes, stops, or closes.
func TestWorkerHistoryWireMatchesStoreAndStaysTrueAfterClose(t *testing.T) {
	ctx := t.Context()
	env := newWorkerHistoryTestEnv(t)
	coord := workerrecords.Actor{SessionID: env.sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: env.sessionID}

	created, err := env.records.CreateWorker(ctx, coord, workerrecords.Op{ID: "op-create-i12"}, workerrecords.WorkerSpec{
		Name:           "runner",
		AgentType:      "implementer",
		ScopeMode:      "write",
		Charter:        wire.WorkerTaskCharter{Goal: "Deliver in parts"},
		ChildSessionID: env.childID,
	})
	testutil.FailErr(t, "create worker", err)
	_, err = env.records.SetResultsAhead(ctx, coord, workerrecords.Op{ID: "op-ahead-zero"}, created.WorkerID, 0)
	testutil.FailErr(t, "set results_ahead=0", err)

	enqueue := func(jobID string, status wire.WorkerStatus) {
		t.Helper()
		var res *wire.WorkerResult
		if status == wire.WorkerStatusComplete {
			res = &wire.WorkerResult{
				Status:           "complete",
				CompletionReport: &wire.WorkerCompletionReport{LegStatus: "complete"},
			}
		}
		_, err := env.queue.Enqueue(ctx, wire.WorkerTask{
			ID: jobID, ProjectID: env.projectID, ParentSessionID: env.sessionID, ChildSessionID: env.childID,
			AgentType: "implementer", Status: status, ExecutionTarget: wire.ExecutionTargetLocal,
			Prompt: "work " + jobID, Brief: "Deliver in parts", Result: res,
		})
		testutil.FailErr(t, "enqueue "+jobID, err)
	}
	settle := func(jobID string, nextRound sql.NullInt64, nextRefused string) {
		t.Helper()
		now := timelayout.Format(time.Now().UTC())
		resID := uuid.NewString()
		_, err := env.sqlDB.ExecContext(ctx, `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, ?, 'complete', ?)`, resID, jobID, now)
		testutil.FailErr(t, "insert result", err)
		_, err = db.New(env.sqlDB).SettleWorkerRoundByJob(ctx, db.SettleWorkerRoundByJobParams{
			SettledAt:   db.NullString(now),
			NextRound:   nextRound,
			NextRefused: nextRefused,
			JobID:       jobID,
		})
		testutil.FailErr(t, "settle round", err)
	}

	job1, job2, job3 := uuid.NewString(), uuid.NewString(), uuid.NewString()
	enqueue(job1, wire.WorkerStatusComplete)
	_, err = env.records.AdmitRound(ctx, coord, workerrecords.Op{ID: "admit-r1"}, created.WorkerID, workerrecords.RoundSpec{
		JobID: job1, StartedBy: wire.WorkerRoundStartedByDispatch, ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit r1", err)
	settle(job1, sql.NullInt64{Int64: 2, Valid: true}, "")

	enqueue(job2, wire.WorkerStatusComplete)
	_, err = env.records.AdmitRound(ctx, coord, workerrecords.Op{ID: "admit-r2"}, created.WorkerID, workerrecords.RoundSpec{
		JobID: job2, StartedBy: wire.WorkerRoundStartedByContinuation, ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit r2", err)
	settle(job2, sql.NullInt64{}, string(wire.WorkerRoundNextRefusedResultsWaiting))

	enqueue(job3, wire.WorkerStatusComplete)
	_, err = env.records.AdmitRound(ctx, coord, workerrecords.Op{ID: "admit-r3"}, created.WorkerID, workerrecords.RoundSpec{
		JobID: job3, StartedBy: wire.WorkerRoundStartedByInstruction, ExecutionTarget: "local", Instruction: "Finish up",
	})
	testutil.FailErr(t, "admit r3", err)
	settle(job3, sql.NullInt64{}, "")

	checkHistory := func(wantState wire.WorkerState) {
		t.Helper()
		rec, page := env.getHistory(t, url.Values{
			"project_id": {env.projectID},
			"session_id": {env.sessionID},
			"worker":     {"runner"},
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
		}
		if page.State != wantState {
			t.Fatalf("state = %q, want %q", page.State, wantState)
		}
		if page.ResultsAhead == nil || *page.ResultsAhead != 0 {
			t.Fatalf("results_ahead = %v, want 0", page.ResultsAhead)
		}
		if len(page.Rounds) != 3 {
			t.Fatalf("rounds = %d, want 3", len(page.Rounds))
		}
		if page.Rounds[0].StartedBy != wire.WorkerRoundStartedByDispatch || page.Rounds[0].NextRound != 2 || page.Rounds[0].NextRefused != "" {
			t.Fatalf("round 1 = %+v", page.Rounds[0])
		}
		if page.Rounds[1].StartedBy != wire.WorkerRoundStartedByContinuation || page.Rounds[1].NextRound != 0 || page.Rounds[1].NextRefused != wire.WorkerRoundNextRefusedResultsWaiting {
			t.Fatalf("round 2 = %+v", page.Rounds[1])
		}
		if page.Rounds[2].StartedBy != wire.WorkerRoundStartedByInstruction || page.Rounds[2].NextRound != 0 || page.Rounds[2].NextRefused != "" {
			t.Fatalf("round 3 = %+v", page.Rounds[2])
		}
		if wantState == wire.WorkerStateClosed {
			for i, rd := range page.Rounds {
				if len(rd.Operations) != 0 {
					t.Fatalf("closed round %d operations = %v, want empty", i+1, rd.Operations)
				}
			}
		} else if fmt.Sprint(page.Rounds[0].Operations) != fmt.Sprint([]wire.WorkerResultOperation{wire.WorkerResultOpAccount}) {
			t.Fatalf("delivered round 1 operations = %v, want [account]", page.Rounds[0].Operations)
		}
	}

	// While delivered, history matches store.
	checkHistory(wire.WorkerStateDelivered)

	// After the worker is closed, settled round history (next_round, next_refused) stays true (I27).
	_, err = env.records.Close(ctx, coord, workerrecords.Op{ID: "op-close-i27"}, created.WorkerID, "done")
	testutil.FailErr(t, "close worker", err)
	checkHistory(wire.WorkerStateClosed)
}

// Invariant I36: a person's stop addresses the durable worker record, records
// stop_requested_at on the worker row, and immediately cancels the active round.
func TestStopWorkerEndpointAddressesWorkerAndPreventsContinuation(t *testing.T) {
	ctx := t.Context()
	env := newWorkerHistoryTestEnv(t)
	coord := workerrecords.Actor{SessionID: env.sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: env.sessionID}

	created, err := env.records.CreateWorker(ctx, coord, workerrecords.Op{ID: "op-create-i36"}, workerrecords.WorkerSpec{
		Name:           "stopper",
		AgentType:      "implementer",
		ScopeMode:      "read",
		Charter:        wire.WorkerTaskCharter{Goal: "Long task"},
		ChildSessionID: env.childID,
	})
	testutil.FailErr(t, "create worker", err)

	job1 := uuid.NewString()
	_, err = env.queue.Enqueue(ctx, wire.WorkerTask{
		ID: job1, ProjectID: env.projectID, ParentSessionID: env.sessionID, ChildSessionID: env.childID,
		AgentType: "implementer", Status: wire.WorkerStatusPending, ExecutionTarget: wire.ExecutionTargetLocal,
		Prompt: "round 1", Brief: "Long task",
	})
	testutil.FailErr(t, "enqueue job1", err)
	_, err = env.records.AdmitRound(ctx, coord, workerrecords.Op{ID: "admit-i36-1"}, created.WorkerID, workerrecords.RoundSpec{
		JobID: job1, ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit round 1", err)

	postStop := func(workerID string) *httptest.ResponseRecorder {
		req := newAuthedRequest(http.MethodPost, "/v1/workers/"+workerID+"/stop", nil)
		rec := httptest.NewRecorder()
		env.srv.ServeHTTP(rec, req)
		return rec
	}

	// Unknown worker returns 404.
	if rec := postStop(uuid.NewString()); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown worker stop status = %d, want 404: %s", rec.Code, rec.Body.String())
	}

	// Live worker stop returns 202, sets stop_requested_at, and cancels the active job.
	rec := postStop(created.WorkerID)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("live worker stop status = %d, want 202: %s", rec.Code, rec.Body.String())
	}
	var stopResp wire.WorkerStopResponse
	testutil.FailErr(t, "decode stop response", json.Unmarshal(rec.Body.Bytes(), &stopResp))
	if stopResp.WorkerID != created.WorkerID || stopResp.WorkerName != "stopper" || stopResp.JobID != job1 {
		t.Fatalf("stop response = %+v", stopResp)
	}
	wRow, err := db.New(env.sqlDB).GetWorker(ctx, created.WorkerID)
	testutil.FailErr(t, "get worker row", err)
	if !wRow.StopRequestedAt.Valid {
		t.Fatalf("stop_requested_at not set on worker row after POST /v1/workers/{id}/stop")
	}
	task, ok := env.queue.Get(job1)
	if !ok || task.Status != wire.WorkerStatusCanceled {
		t.Fatalf("job1 status = %v (ok=%v), want canceled", task, ok)
	}

	// Stopping again after no active round returns 409 conflict.
	if rec := postStop(created.WorkerID); rec.Code != http.StatusConflict {
		t.Fatalf("already-stopped worker status = %d, want 409: %s", rec.Code, rec.Body.String())
	}
}
