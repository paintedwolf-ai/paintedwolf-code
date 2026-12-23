package api

import (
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
	"github.com/lycaon/lycaon/internal/session/workerresults"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testtool"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerrecords/recordstest"
	"github.com/lycaon/lycaon/internal/workerroster"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type workerHistoryTestEnv struct {
	srv      *Server
	sqlDB    *db.Store
	store    *store.Repositories
	projects *project.SQLRegistry
	queue    *worker.SQLQueue
	tasks    *worker.TaskReads
	// investigations applies reviewed investigation transfers.
	investigations workerresults.InvestigationAssignments
	records        *workerrecords.Store
	projectID      string
	sessionID      string
	childID        string
}

func newWorkerHistoryTestEnv(t *testing.T) *workerHistoryTestEnv {
	t.Helper()
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "worker-history.db")
	st := store.NewSQL(sqlDB)
	projReg := project.NewSQLRegistry(sqlDB)
	services := worker.NewSQLServices(sqlDB, 1)
	queue, tasks := services.Queue, services.Tasks
	records := recordstest.New(t, sqlDB)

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
			Tasks:        tasks,
			WorkerCancel: &worker.CancelService{Queue: queue, Tasks: tasks},
		},
	})

	return &workerHistoryTestEnv{
		srv:            srv,
		sqlDB:          sqlDB,
		store:          st,
		projects:       projReg,
		queue:          queue,
		tasks:          tasks,
		investigations: services.Investigations,
		records:        records,
		projectID:      proj.ID,
		sessionID:      sess.ID,
		childID:        child.ID,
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

	enqueueTask := func(jobID string) {
		t.Helper()
		_, err := env.queue.Enqueue(ctx, wire.WorkerTask{
			ID:              jobID,
			ProjectID:       env.projectID,
			ParentSessionID: env.sessionID,
			ChildSessionID:  env.childID,
			AgentType:       "implementer",
			Status:          wire.WorkerStatusRunning,
			ExecutionTarget: wire.ExecutionTargetLocal,
			Prompt:          "work " + jobID,
			Brief:           "Fix retry backoff",
		})
		testutil.FailErr(t, "enqueue "+jobID, err)
	}

	settleRound := func(jobID, resultID, checkpointID string) {
		t.Helper()
		now := timelayout.Format(time.Now().UTC())
		_, err := env.sqlDB.ExecContext(ctx, `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, ?, 'complete', ?)`, resultID, jobID, now)
		testutil.FailErr(t, "insert result "+resultID, err)
		result, err := json.Marshal(wire.WorkerResult{Status: "complete", CompletionReport: &wire.WorkerCompletionReport{LegStatus: "complete"}})
		testutil.FailErr(t, "encode result "+resultID, err)
		_, err = env.sqlDB.ExecContext(ctx, `UPDATE worker_jobs SET status = 'complete', result_json = ?, completed_at = ? WHERE id = ?`, string(result), now, jobID)
		testutil.FailErr(t, "finish "+jobID, err)
		_, err = db.New(env.sqlDB).SettleWorkerRoundByJob(ctx, db.SettleWorkerRoundByJobParams{
			SettledAt:    db.NullString(now),
			CheckpointID: checkpointID,
			JobID:        jobID,
		})
		testutil.FailErr(t, "settle "+jobID, err)
	}

	job1, res1 := uuid.NewString(), uuid.NewString()
	enqueueTask(job1)
	_, err = env.records.AdmitRound(ctx, coord, workerrecords.Op{ID: "admit-1"}, created.WorkerID, workerrecords.RoundSpec{JobID: job1, ExecutionTarget: "local"})
	testutil.FailErr(t, "admit round 1", err)
	settleRound(job1, res1, "cp-1")
	_, err = env.records.SetChange(ctx, coord, workerrecords.Op{ID: "shelve-1"}, res1, workerrecords.Change{State: workerrecords.ChangeShelved, ShelveReason: "defer until API freeze"})
	testutil.FailErr(t, "shelve round 1", err)

	job2, res2 := uuid.NewString(), uuid.NewString()
	enqueueTask(job2)
	started2, err := env.records.AdmitRound(ctx, coord, workerrecords.Op{ID: "start-2"}, created.WorkerID, workerrecords.RoundSpec{
		JobID: job2, StartedBy: wire.WorkerRoundStartedByInstruction, ExecutionTarget: "local", Instruction: "Add jitter to the retry timer",
	})
	testutil.FailErr(t, "start round 2", err)
	_, err = env.records.Messages.RecordReads(ctx, child, []workerrecords.MessageRef{{WorkerID: created.WorkerID, Seq: started2.InstructionSeq}}, workerrecords.ReadSourcePresented, "resp-r2")
	testutil.FailErr(t, "record round 2 opening read", err)
	notApplied, err := env.records.AppendMessage(ctx, coord, workerrecords.Op{ID: "msg-late"}, created.WorkerID, workerrecords.MessageSpec{Body: "Late note arriving as round 2 settled"})
	testutil.FailErr(t, "append late instruction", err)
	settleRound(job2, res2, "")

	job3 := uuid.NewString()
	enqueueTask(job3)
	started3, err := env.records.AdmitRound(ctx, coord, workerrecords.Op{ID: "start-3"}, created.WorkerID, workerrecords.RoundSpec{
		JobID: job3, StartedBy: wire.WorkerRoundStartedByInstruction, ExecutionTarget: "local",
		Instruction: "Verify zero-duration floor", Goal: "Fix retry backoff and its zero-duration floor",
	})
	testutil.FailErr(t, "start round 3", err)
	_, err = env.records.Messages.RecordReads(ctx, child, []workerrecords.MessageRef{{WorkerID: created.WorkerID, Seq: started3.InstructionSeq}}, workerrecords.ReadSourcePresented, "resp-r3")
	testutil.FailErr(t, "record round 3 opening read", err)
	queued, err := env.records.AppendMessage(ctx, coord, workerrecords.Op{ID: "msg-queued"}, created.WorkerID, workerrecords.MessageSpec{Body: "Also check negative duration inputs"})
	testutil.FailErr(t, "append queued instruction", err)
	wmsg, err := env.records.AppendMessage(ctx, child, workerrecords.Op{ID: "msg-worker"}, created.WorkerID, workerrecords.MessageSpec{Body: "Found negative duration input in caller test", NeedsReply: true})
	testutil.FailErr(t, "append worker message", err)

	for _, target := range []string{job1, created.WorkerID, env.childID} {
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
		if page.Rounds[1].ResultDisposition != wire.WorkerResultUnaccounted || page.Rounds[1].ResultHandle != res2 {
			t.Fatalf("round 2 disposition = %+v", page.Rounds[1])
		}
		if page.Messages[0].Seq != int(started2.InstructionSeq) || !page.Messages[0].Read || page.Messages[0].ReadState != wire.WorkerMessageReadStateRead || page.Messages[0].ReadAt == "" {
			t.Fatalf("msg 0 = %+v", page.Messages[0])
		}
		if page.Messages[1].Seq != int(notApplied.Seq) || page.Messages[1].Read || page.Messages[1].ReadState != wire.WorkerMessageReadStateUnread || page.Messages[1].ReadAt != "" {
			t.Fatalf("msg 1 = %+v", page.Messages[1])
		}
		if page.Messages[2].Seq != int(started3.InstructionSeq) || !page.Messages[2].Read || page.Messages[2].ReadState != wire.WorkerMessageReadStateRead || page.Messages[2].ReadAt == "" {
			t.Fatalf("msg 2 = %+v", page.Messages[2])
		}
		if page.Messages[3].Seq != int(queued.Seq) || page.Messages[3].Read || page.Messages[3].ReadState != wire.WorkerMessageReadStateUnread || page.Messages[3].ReadAt != "" {
			t.Fatalf("msg 3 = %+v", page.Messages[3])
		}
		if page.Messages[4].Seq != int(wmsg.Seq) || page.Messages[4].SenderRole != wire.WorkerMessageSenderWorker || page.Messages[4].Read || page.Messages[4].ReadState != wire.WorkerMessageReadStateUnread || page.Messages[4].ReplyState != wire.WorkerReplyStateWaiting {
			t.Fatalf("msg 4 = %+v", page.Messages[4])
		}
	}

	// Paging backwards by round and message cursor returns older entries only.
	recOlder, older := env.getHistory(t, url.Values{
		"project_id":   {env.projectID},
		"session_id":   {env.sessionID},
		"worker":       {created.WorkerID},
		"before_round": {"3"},
		"before":       {fmt.Sprintf("%d", started3.InstructionSeq)},
	})
	if recOlder.Code != http.StatusOK || len(older.Rounds) != 2 || len(older.Messages) != 2 {
		t.Fatalf("paged history status=%d rounds=%d msgs=%d", recOlder.Code, len(older.Rounds), len(older.Messages))
	}

	// Viewing history from Den leaves coordinator unread state untouched.
	reads, err := env.records.Messages.Reads(ctx, coord, created.WorkerID, env.sessionID)
	testutil.FailErr(t, "coordinator reads", err)
	if len(reads) != 0 {
		t.Fatalf("GET /v1/workers/history recorded coordinator reads: %+v", reads)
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
			SourceToolCallID: "call-r1", AgentType: "implementer", Status: wire.WorkerStatusRunning,
			Prompt: "round 1", Brief: "Audit imports", ExecutionTarget: wire.ExecutionTargetLocal, CreatedAt: base,
		},
		{
			ID: job2, ProjectID: env.projectID, ParentSessionID: env.sessionID, ChildSessionID: env.childID,
			AgentType: "implementer", Status: wire.WorkerStatusRunning,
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
		_, err = env.sqlDB.ExecContext(ctx, `UPDATE worker_jobs SET status = 'complete', completed_at = ? WHERE id = ?`, now, jobID)
		testutil.FailErr(t, "finish "+jobID, err)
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
		"worker":     {created.WorkerID},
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

	assertAppendOnlySummarySupersedesRoundSummary(t, env, created.WorkerID, job2, base)
}

func assertAppendOnlySummarySupersedesRoundSummary(t *testing.T, env *workerHistoryTestEnv, workerID, job2 string, base time.Time) {
	t.Helper()
	ctx := t.Context()
	testutil.FailErr(t, "append newer append-only summaries", env.store.Transcript.AppendMessages(ctx, env.sessionID,
		wire.Message{
			ID: uuid.NewString(), Role: wire.MessageRoleUser, Origin: wire.MessageOriginHost,
			Authority: wire.ContentAuthorityNone, TrustTier: wire.ContentTrustTierTrusted,
			Visibility: wire.MessageVisibilityInternal, WorkerID: job2,
			Content: "Round 2 held intermediate.",
			WorkerSummary: &wire.WorkerSummaryMeta{
				WorkerID: job2, ChildSessionID: env.childID, AgentType: "implementer",
				Status: wire.WorkerSummaryStatusHeld, Envelope: "Round 2 held intermediate.",
			},
			CreatedAt: base.Add(30 * time.Second),
		},
		wire.Message{
			ID: uuid.NewString(), Role: wire.MessageRoleUser, Origin: wire.MessageOriginHost,
			Authority: wire.ContentAuthorityNone, TrustTier: wire.ContentTrustTierTrusted,
			Visibility: wire.MessageVisibilityInternal, WorkerID: job2,
			Content: "Round 2 final append-only completion.",
			WorkerSummary: &wire.WorkerSummaryMeta{
				WorkerID: job2, ChildSessionID: env.childID, AgentType: "implementer",
				Status: wire.WorkerSummaryStatusComplete, Envelope: "Round 2 final append-only completion.",
			},
			CreatedAt: base.Add(40 * time.Second),
		},
	))
	recHist2, hist2 := env.getHistory(t, url.Values{
		"project_id": {env.projectID},
		"session_id": {env.sessionID},
		"worker":     {workerID},
	})
	if recHist2.Code != http.StatusOK {
		t.Fatalf("history2 status = %d: %s", recHist2.Code, recHist2.Body.String())
	}
	if hist2.WorkerID != workerID || len(hist2.Rounds) != 2 {
		t.Fatalf("updated history returned worker %q with %d rounds", hist2.WorkerID, len(hist2.Rounds))
	}
	if hist2.Rounds[1].WorkerSummary == nil ||
		hist2.Rounds[1].WorkerSummary.Status != wire.WorkerSummaryStatusComplete ||
		hist2.Rounds[1].WorkerSummary.Envelope != "Round 2 final append-only completion." {
		t.Fatalf("round 2 did not resolve newest append-only summary: %+v", hist2.Rounds[1].WorkerSummary)
	}
}

func TestWorkerHistoryWireMatchesStore(t *testing.T) {
	ctx := t.Context()
	env := newWorkerHistoryTestEnv(t)
	coord := workerrecords.Actor{SessionID: env.sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: env.sessionID}
	child := workerrecords.Actor{SessionID: env.childID, Role: workerrecords.RoleWorker, PrincipalID: env.childID}
	roster := workerroster.Source{
		Reader: workerops.Reader{Records: env.records, Jobs: env.tasks},
	}

	created, err := env.records.CreateWorker(ctx, coord, workerrecords.Op{ID: "question-create"}, workerrecords.WorkerSpec{
		Name:           "verify",
		AgentType:      "implementer",
		ScopeMode:      "write",
		Charter:        wire.WorkerTaskCharter{Goal: "Check wire parity"},
		ChildSessionID: env.childID,
	})
	testutil.FailErr(t, "create worker", err)

	enqueue := func(jobID string, status wire.WorkerStatus) {
		t.Helper()
		_, err := env.queue.Enqueue(ctx, wire.WorkerTask{
			ID: jobID, ProjectID: env.projectID, ParentSessionID: env.sessionID, ChildSessionID: env.childID,
			AgentType: "implementer", Status: status, ExecutionTarget: wire.ExecutionTargetLocal,
			Prompt: "run " + jobID, Brief: "Check wire parity",
		})
		testutil.FailErr(t, "enqueue "+jobID, err)
	}
	settle := func(jobID string) {
		t.Helper()
		now := timelayout.Format(time.Now().UTC())
		resID := uuid.NewString()
		_, err := env.sqlDB.ExecContext(ctx, `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, ?, 'complete', ?)`, resID, jobID, now)
		testutil.FailErr(t, "insert result", err)
		_, err = db.New(env.sqlDB).SettleWorkerRoundByJob(ctx, db.SettleWorkerRoundByJobParams{
			SettledAt: db.NullString(now), JobID: jobID,
		})
		testutil.FailErr(t, "settle "+jobID, err)
	}
	boardRow := func() wire.BoardWorker {
		t.Helper()
		rows, err := roster.Board(ctx, env.sessionID)
		testutil.FailErr(t, "board", err)
		for _, r := range rows {
			if r.WorkerID == created.WorkerID {
				return r
			}
		}
		t.Fatalf("worker %s missing from board", created.WorkerID)
		return wire.BoardWorker{}
	}
	assertWireMatchesStore := func(step string) {
		t.Helper()
		assertWorkerHistoryWireMatchesStore(t, env, coord, created.WorkerID, step)
	}

	rev0 := boardRow().MessageHistoryRevision
	assertWireMatchesStore("initial")

	// 1. Round 1 starts with instruction seq 1.
	job1 := uuid.NewString()
	enqueue(job1, wire.WorkerStatusRunning)
	r1, err := env.records.AdmitRound(ctx, coord, workerrecords.Op{ID: "question-r1"}, created.WorkerID, workerrecords.RoundSpec{
		JobID: job1, ExecutionTarget: "local", Instruction: "First instruction",
	})
	testutil.FailErr(t, "start round 1", err)
	rev1 := boardRow().MessageHistoryRevision
	if rev1 <= rev0 {
		t.Fatalf("arrival did not advance revision: %d -> %d", rev0, rev1)
	}
	assertWireMatchesStore("after start round 1")

	// 2. Worker reads seq 1; repeat read must not advance revision.
	_, err = env.records.Messages.RecordReads(ctx, child, []workerrecords.MessageRef{{WorkerID: created.WorkerID, Seq: r1.InstructionSeq}}, workerrecords.ReadSourcePresented, "resp-1")
	testutil.FailErr(t, "read seq 1", err)
	rev2 := boardRow().MessageHistoryRevision
	if rev2 <= rev1 {
		t.Fatalf("read did not advance revision: %d -> %d", rev1, rev2)
	}
	_, err = env.records.Messages.RecordReads(ctx, child, []workerrecords.MessageRef{{WorkerID: created.WorkerID, Seq: r1.InstructionSeq}}, workerrecords.ReadSourcePresented, "resp-1b")
	testutil.FailErr(t, "repeat read seq 1", err)
	if revRepeat := boardRow().MessageHistoryRevision; revRepeat != rev2 {
		t.Fatalf("repeat read changed revision: %d -> %d", rev2, revRepeat)
	}
	assertWireMatchesStore("after read seq 1")

	// 3. Mid-round instruction seq 2 arrives, then is blocked by screening.
	blockedMsg, err := env.records.AppendMessage(ctx, coord, workerrecords.Op{ID: "question-msg2"}, created.WorkerID, workerrecords.MessageSpec{
		Body: "Secret-bearing instruction",
	})
	testutil.FailErr(t, "append msg 2", err)
	rev3 := boardRow().MessageHistoryRevision
	if rev3 <= rev2 {
		t.Fatalf("arrival msg 2 did not advance revision: %d -> %d", rev2, rev3)
	}
	testutil.FailErr(t, "block msg 2", env.records.Messages.RecordBlock(ctx, child, created.WorkerID, blockedMsg.Seq, workerrecords.BlockReasonScreened))
	rev4 := boardRow().MessageHistoryRevision
	if rev4 <= rev3 {
		t.Fatalf("block did not advance revision: %d -> %d", rev3, rev4)
	}
	assertWireMatchesStore("after block msg 2")

	// 4. Mid-round instruction seq 3 arrives unread, round 1 settles, round 2 opens carrying seq 3.
	carriedMsg, err := env.records.AppendMessage(ctx, coord, workerrecords.Op{ID: "question-msg3"}, created.WorkerID, workerrecords.MessageSpec{
		Body: "Carry into next round",
	})
	testutil.FailErr(t, "append msg 3", err)
	settle(job1)
	job2 := uuid.NewString()
	enqueue(job2, wire.WorkerStatusRunning)
	_, err = env.records.AdmitRound(ctx, coord, workerrecords.Op{ID: "question-r2"}, created.WorkerID, workerrecords.RoundSpec{
		JobID: job2, ExecutionTarget: "local", Instruction: "Round 2 instruction",
	})
	testutil.FailErr(t, "start round 2", err)
	testutil.FailErr(t, "carry seq 3 into round 2 opening", db.New(env.sqlDB).InsertWorkerRoundOpening(ctx, db.InsertWorkerRoundOpeningParams{
		WorkerID: created.WorkerID, Round: 2, Seq: carriedMsg.Seq,
	}))
	rev5 := boardRow().MessageHistoryRevision
	if rev5 <= rev4 {
		t.Fatalf("round 2 + opening did not advance revision: %d -> %d", rev4, rev5)
	}
	assertWireMatchesStore("after carried opening")

	// 5. Worker sends message with needs_reply=true; board reflects unread_message_count=1, replies_waiting=1.
	wAsk, err := env.records.AppendMessage(ctx, child, workerrecords.Op{ID: "question-wask"}, created.WorkerID, workerrecords.MessageSpec{
		Body: "Need answer on API shape", NeedsReply: true,
	})
	testutil.FailErr(t, "worker needs_reply", err)
	rowAsk := boardRow()
	if rowAsk.UnreadMessageCount != 1 || rowAsk.RepliesWaiting != 1 || rowAsk.MessageHistoryRevision <= rev5 {
		t.Fatalf("board after worker ask = %+v (prev rev %d)", rowAsk, rev5)
	}
	assertWireMatchesStore("after worker ask")

	// 6. Coordinator reads wAsk: unread drops to 0, replies_waiting stays 1, revision advances.
	_, err = env.records.Messages.RecordReads(ctx, coord, []workerrecords.MessageRef{{WorkerID: created.WorkerID, Seq: wAsk.Seq}}, workerrecords.ReadSourceQuery, "q-1")
	testutil.FailErr(t, "coord read wAsk", err)
	rowRead := boardRow()
	if rowRead.UnreadMessageCount != 0 || rowRead.RepliesWaiting != 1 || rowRead.MessageHistoryRevision <= rowAsk.MessageHistoryRevision {
		t.Fatalf("board after coord read = %+v (prev rev %d)", rowRead, rowAsk.MessageHistoryRevision)
	}
	assertWireMatchesStore("after coord read")

	// 7. Coordinator answers wAsk: replies_waiting drops to 0, reply_state becomes answered, revision advances.
	_, err = env.records.AppendMessage(ctx, coord, workerrecords.Op{ID: "question-answer"}, created.WorkerID, workerrecords.MessageSpec{
		Body: "Use snake_case", ReplyTo: []int64{wAsk.Seq},
	})
	testutil.FailErr(t, "coord answer", err)
	rowAnswered := boardRow()
	if rowAnswered.RepliesWaiting != 0 || rowAnswered.MessageHistoryRevision <= rowRead.MessageHistoryRevision {
		t.Fatalf("board after coord answer = %+v (prev rev %d)", rowAnswered, rowRead.MessageHistoryRevision)
	}
	assertWireMatchesStore("after coord answer")

	// 8. Second worker question left unanswered, then worker closed -> reply_state becomes ended and revision advances.
	_, err = env.records.AppendMessage(ctx, child, workerrecords.Op{ID: "question-wask2"}, created.WorkerID, workerrecords.MessageSpec{
		Body: "Another question", NeedsReply: true,
	})
	testutil.FailErr(t, "worker second ask", err)
	revBeforeClose, err := env.records.Messages.HistoryRevision(ctx, coord, created.WorkerID)
	testutil.FailErr(t, "rev before close", err)
	settle(job2)
	_, err = env.records.Close(ctx, coord, workerrecords.Op{ID: "question-close"}, created.WorkerID, "done")
	testutil.FailErr(t, "close worker", err)
	revAfterClose, err := env.records.Messages.HistoryRevision(ctx, coord, created.WorkerID)
	testutil.FailErr(t, "rev after close", err)
	if revAfterClose <= revBeforeClose {
		t.Fatalf("closing worker did not advance revision on reply end: %d -> %d", revBeforeClose, revAfterClose)
	}
	assertWireMatchesStore("after close")
}

func assertWorkerHistoryWireMatchesStore(t *testing.T, env *workerHistoryTestEnv, coord workerrecords.Actor, workerID, step string) {
	t.Helper()
	ctx := t.Context()
	rec, hist := env.getHistory(t, url.Values{
		"project_id": {env.projectID},
		"session_id": {env.sessionID},
		"worker":     {workerID},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: history status %d: %s", step, rec.Code, rec.Body.String())
	}
	coordReads, err := env.records.Messages.Reads(ctx, coord, workerID, env.sessionID)
	testutil.FailErr(t, step+" coord reads", err)
	workerReads, err := env.records.Messages.Reads(ctx, coord, workerID, env.childID)
	testutil.FailErr(t, step+" worker reads", err)
	coordBlocks, err := env.records.Messages.Blocks(ctx, coord, workerID, env.sessionID)
	testutil.FailErr(t, step+" coord blocks", err)
	workerBlocks, err := env.records.Messages.Blocks(ctx, coord, workerID, env.childID)
	testutil.FailErr(t, step+" worker blocks", err)
	openings, err := env.records.Messages.LatestRoundOpenings(ctx, coord, workerID)
	testutil.FailErr(t, step+" round openings", err)
	replyReqs, err := env.records.Messages.ReplyRequests(ctx, coord, workerID)
	testutil.FailErr(t, step+" reply requests", err)
	replyBySeq := make(map[int64]workerrecords.ReplyState, len(replyReqs))
	for _, r := range replyReqs {
		replyBySeq[r.Seq] = r.State
	}
	for _, m := range hist.Messages {
		seq := int64(m.Seq)
		if m.Read != (m.ReadAt != "") {
			t.Fatalf("%s: seq %d read=%v read_at=%q must agree", step, m.Seq, m.Read, m.ReadAt)
		}
		reads, blocks := coordReads, coordBlocks
		if m.SenderRole == wire.WorkerMessageSenderCoordinator {
			reads, blocks = workerReads, workerBlocks
		}
		if r, ok := reads[seq]; ok {
			if !m.Read || m.ReadState != wire.WorkerMessageReadStateRead || m.ReadAt != r.ReadAt || m.BlockedReason != "" {
				t.Fatalf("%s: seq %d read mismatch: wire=%+v store=%+v", step, m.Seq, m, r)
			}
		} else if b, ok := blocks[seq]; ok {
			if m.Read || m.ReadState != wire.WorkerMessageReadStateBlocked || m.ReadAt != "" || m.BlockedReason != wire.WorkerMessageBlockReason(b.Reason) {
				t.Fatalf("%s: seq %d block mismatch: wire=%+v store=%+v", step, m.Seq, m, b)
			}
		} else {
			if m.Read || m.ReadState != wire.WorkerMessageReadStateUnread || m.ReadAt != "" || m.BlockedReason != "" {
				t.Fatalf("%s: seq %d unread mismatch: wire=%+v", step, m.Seq, m)
			}
		}
		wantOpened := 0
		if m.SenderRole == wire.WorkerMessageSenderCoordinator {
			if o := openings[seq]; o > 0 && int(o) != m.RoundOrdinal {
				wantOpened = int(o)
			}
		}
		if m.OpenedRound != wantOpened {
			t.Fatalf("%s: seq %d opened_round=%d, want %d", step, m.Seq, m.OpenedRound, wantOpened)
		}
		wantReply := wire.WorkerReplyState(replyBySeq[seq])
		if m.ReplyState != wantReply {
			t.Fatalf("%s: seq %d reply_state=%q, want %q", step, m.Seq, m.ReplyState, wantReply)
		}
	}
}
