package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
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
	"github.com/lycaon/lycaon/internal/workerstate"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type workerHistoryTestEnv struct {
	srv      *Server
	sqlDB    *db.Store
	store    *store.Repositories
	projects *project.SQLRegistry
	queue    *worker.SQLQueue
	tasks    *worker.TaskReads
	records  *workerrecords.Store
	// databases holds every actor's private database files once bound.
	databases string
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
	services := worker.NewSQLServices(sqlDB, 1)
	queue, tasks := services.Queue, services.Tasks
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
			Workers: queue,
			Tasks:   tasks,
		},
	})

	return &workerHistoryTestEnv{
		srv:       srv,
		sqlDB:     sqlDB,
		store:     st,
		projects:  projReg,
		queue:     queue,
		tasks:     tasks,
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

func (e *workerHistoryTestEnv) enqueueHistoryJob(t *testing.T, jobID string, status wire.WorkerStatus, private wire.WorkerChangeReport) {
	ctx := t.Context()
	t.Helper()
	var res *wire.WorkerResult
	if status == wire.WorkerStatusComplete {
		res = &wire.WorkerResult{
			Status:           "complete",
			ChangeReport:     &private,
			CompletionReport: &wire.WorkerCompletionReport{LegStatus: "complete"},
		}
	}
	_, err := e.queue.Enqueue(ctx, wire.WorkerTask{
		ID:              jobID,
		ProjectID:       e.projectID,
		ParentSessionID: e.sessionID,
		ChildSessionID:  e.childID,
		AgentType:       "implementer",
		Status:          status,
		ExecutionTarget: wire.ExecutionTargetLocal,
		Prompt:          "work " + jobID,
		Brief:           "Fix retry backoff",
		Result:          res,
	})
	testutil.FailErr(t, "enqueue "+jobID, err)
}

func (e *workerHistoryTestEnv) settleHistoryRound(t *testing.T, jobID, resultID, checkpointID string) {
	ctx := t.Context()
	t.Helper()
	now := timelayout.Format(time.Now().UTC())
	_, err := e.sqlDB.ExecContext(ctx, `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, ?, 'complete', ?)`, resultID, jobID, now)
	testutil.FailErr(t, "insert result "+resultID, err)
	_, err = db.New(e.sqlDB).SettleWorkerRoundByJob(ctx, db.SettleWorkerRoundByJobParams{
		SettledAt:    db.NullString(now),
		CheckpointID: checkpointID,
		JobID:        jobID,
	})
	testutil.FailErr(t, "settle "+jobID, err)
}

func (e *workerHistoryTestEnv) listedResult(t *testing.T, id string) *wire.WorkerResult {
	t.Helper()
	req := newAuthedRequest(http.MethodGet, "/v1/workers?project_id="+e.projectID+"&session_id="+e.sessionID, nil)
	list := httptest.NewRecorder()
	e.srv.ServeHTTP(list, req)
	var jobs wire.WorkerListResponse
	testutil.FailErr(t, "decode worker list", json.Unmarshal(list.Body.Bytes(), &jobs))
	for _, job := range jobs.Workers {
		if job.ID == id {
			return job.Result
		}
	}
	t.Fatalf("worker %s missing from response %d", id, list.Code)
	return nil
}

func TestGetWorkerHistoryProjectsParkedAndDistinctWireReasons(t *testing.T) {
	ctx := t.Context()
	env := newWorkerHistoryTestEnv(t)
	coord := workerrecords.Actor{SessionID: env.sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: env.sessionID}

	parentSess, err := env.store.Sessions.Get(ctx, env.sessionID)
	testutil.FailErr(t, "get parent session", err)
	controlChild, err := env.store.Sessions.CreateChild(ctx, parentSess, wire.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create control child session", err)

	seedWorker := func(name, childID string, status wire.WorkerStatus) string {
		t.Helper()
		created, cErr := env.records.CreateWorker(ctx, coord, workerrecords.Op{ID: "op-create-" + name}, workerrecords.WorkerSpec{
			Name:           name,
			AgentType:      "implementer",
			ScopeMode:      "write",
			Charter:        wire.WorkerTaskCharter{Goal: "goal " + name},
			ChildSessionID: childID,
		})
		testutil.FailErr(t, "create worker "+name, cErr)
		jobID := uuid.NewString()
		_, eErr := env.queue.Enqueue(ctx, wire.WorkerTask{
			ID:              jobID,
			ProjectID:       env.projectID,
			ParentSessionID: env.sessionID,
			ChildSessionID:  childID,
			AgentType:       "implementer",
			Status:          status,
			ExecutionTarget: wire.ExecutionTargetLocal,
			Prompt:          "work " + name,
			Brief:           "goal " + name,
		})
		testutil.FailErr(t, "enqueue "+name, eErr)
		_, aErr := env.records.AdmitRound(ctx, coord, workerrecords.Op{ID: "admit-" + name}, created.WorkerID, workerrecords.RoundSpec{
			JobID:           jobID,
			ExecutionTarget: "local",
		})
		testutil.FailErr(t, "admit "+name, aErr)
		return created.WorkerID
	}

	parkedWorkerID := seedWorker("parked-worker", env.childID, wire.WorkerStatusWaiting)
	queuedWorkerID := seedWorker("queued-worker", controlChild.ID, wire.WorkerStatusPending)

	recParked, histParked := env.getHistory(t, url.Values{
		"project_id": {env.projectID},
		"session_id": {env.sessionID},
		"worker":     {parkedWorkerID},
	})
	if recParked.Code != http.StatusOK {
		t.Fatalf("parked history status = %d: %s", recParked.Code, recParked.Body.String())
	}
	if histParked.State != wire.WorkerStateWorking ||
		histParked.Reason != wire.WorkerStateReasonParked ||
		string(histParked.Reason) != string(workerstate.ReasonParked) {
		t.Fatalf("parked history state=%q reason=%q, want state=%q reason=%q",
			histParked.State, histParked.Reason, wire.WorkerStateWorking, wire.WorkerStateReasonParked)
	}

	recQueued, histQueued := env.getHistory(t, url.Values{
		"project_id": {env.projectID},
		"session_id": {env.sessionID},
		"worker":     {queuedWorkerID},
	})
	if recQueued.Code != http.StatusOK {
		t.Fatalf("queued history status = %d: %s", recQueued.Code, recQueued.Body.String())
	}
	if histQueued.State != wire.WorkerStateWorking ||
		histQueued.Reason != wire.WorkerStateReasonQueued ||
		string(histQueued.Reason) != string(workerstate.ReasonQueued) {
		t.Fatalf("queued history state=%q reason=%q, want state=%q reason=%q",
			histQueued.State, histQueued.Reason, wire.WorkerStateWorking, wire.WorkerStateReasonQueued)
	}
	if histParked.Reason == histQueued.Reason {
		t.Fatalf("control reason must be distinct from parked reason: both %q", histParked.Reason)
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

	public := wire.WorkerChangeReport{
		ChangedPaths: []string{"retry.go"}, Changed: &wire.ChangedPathSummary{Files: 1, Sample: []string{"retry.go"}},
		WorkspaceDirty: true, MutationTools: []string{"edit"}, SurveyTools: []string{"read"}, ReceiptCount: 2,
		DiffStat: []wire.WorkerDiffStat{{Path: "retry.go", Insertions: 3, Deletions: 1}},
	}
	private := public
	private.SourceRevision, private.SourceRootDigest = "revision", "root"
	private.SettledCheckIds = []string{"check"}
	job1 := uuid.NewString()
	res1 := uuid.NewString()
	env.enqueueHistoryJob(t, job1, wire.WorkerStatusComplete, private)
	_, err = env.records.AdmitRound(ctx, coord, workerrecords.Op{ID: "admit-1"}, created.WorkerID, workerrecords.RoundSpec{
		JobID:           job1,
		ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit round 1", err)
	env.settleHistoryRound(t, job1, res1, "cp-1")
	_, err = env.records.SetChange(ctx, coord, workerrecords.Op{ID: "shelve-1"}, res1, workerrecords.Change{
		State:        workerrecords.ChangeShelved,
		ShelveReason: "defer until API freeze",
	})
	testutil.FailErr(t, "shelve round 1", err)

	job2 := uuid.NewString()
	res2 := uuid.NewString()
	env.enqueueHistoryJob(t, job2, wire.WorkerStatusComplete, private)
	started2, err := env.records.StartRound(ctx, coord, workerrecords.Op{ID: "start-2"}, created.WorkerID, workerrecords.RoundStart{
		JobID:           job2,
		ExecutionTarget: "local",
		Instruction:     "Add jitter to the retry timer",
	})
	testutil.FailErr(t, "start round 2", err)
	notApplied, err := env.records.AppendMessage(ctx, coord, workerrecords.Op{ID: "msg-late"}, created.WorkerID, workerrecords.MessageSpec{
		Body: "Late note arriving as round 2 settled",
	})
	testutil.FailErr(t, "append late instruction", err)
	env.settleHistoryRound(t, job2, res2, "")

	job3 := uuid.NewString()
	env.enqueueHistoryJob(t, job3, wire.WorkerStatusRunning, private)
	started3, err := env.records.StartRound(ctx, coord, workerrecords.Op{ID: "start-3"}, created.WorkerID, workerrecords.RoundStart{
		JobID:           job3,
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

	checkReport := func(result *wire.WorkerResult) {
		t.Helper()
		if result == nil || result.ChangeReport == nil {
			t.Fatal("missing worker report")
		}
		if !reflect.DeepEqual(*result.ChangeReport, public) {
			t.Fatalf("public worker report = %+v, want %+v", *result.ChangeReport, public)
		}
	}
	checkReport(env.listedResult(t, job1))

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
		checkReport(page.Rounds[0].Result)
		stored, ok := env.tasks.Get(job1)
		if !ok || stored.Result == nil || !reflect.DeepEqual(stored.Result.ChangeReport, &private) {
			t.Fatal("worker verification identity missing from storage")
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
		assertRoundChangedOnWire(t, rec.Body.Bytes(), job1, job2, job3)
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
		"worker":       {created.WorkerID},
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

// assertRoundChangedOnWire reads "changed" as the client receives it.
func assertRoundChangedOnWire(t *testing.T, body []byte, sealed, empty, running string) {
	t.Helper()
	// Wire JSON must distinguish sealed changed=true, settled empty checkpoint changed=false, and running absent changed.
	var rawWire struct {
		Rounds []map[string]any `json:"rounds"`
	}
	testutil.FailErr(t, "decode raw rounds JSON", json.Unmarshal(body, &rawWire))
	byJob := make(map[string]map[string]any, len(rawWire.Rounds))
	for _, r := range rawWire.Rounds {
		if id, _ := r["worker_id"].(string); id != "" {
			byJob[id] = r
		}
	}
	if v, ok := byJob[sealed]["changed"]; !ok || v != true {
		t.Fatalf("sealed round %s changed = (%v, ok=%v), want (true, true)", sealed, v, ok)
	}
	if v, ok := byJob[empty]["changed"]; !ok || v != false {
		t.Fatalf("settled empty-checkpoint round %s changed = (%v, ok=%v), want (false, true)", empty, v, ok)
	}
	if v, ok := byJob[running]["changed"]; ok {
		t.Fatalf("running round %s unexpectedly serialized changed=%v, want absent", running, v)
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
			SourceCall: wire.WorkerSourceCall{ID: "call-r1"}, AgentType: "implementer", Status: wire.WorkerStatusComplete,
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
	_, err = env.records.StartRound(ctx, coord, workerrecords.Op{ID: "r2"}, created.WorkerID, workerrecords.RoundStart{
		JobID: job2, ExecutionTarget: "local", Instruction: "Second pass",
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
