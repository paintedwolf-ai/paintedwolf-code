package api

import (
	"encoding/json"
	"fmt"
	"math"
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
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerroster"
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

func completeHistoryResult(private wire.WorkerChangeReport) *wire.WorkerResult {
	return &wire.WorkerResult{
		Status:           "complete",
		ChangeReport:     &private,
		CompletionReport: &wire.WorkerCompletionReport{LegStatus: "complete"},
	}
}

func (e *workerHistoryTestEnv) enqueueHistoryJob(t *testing.T, jobID string, status wire.WorkerStatus, private wire.WorkerChangeReport) {
	ctx := t.Context()
	t.Helper()
	var res *wire.WorkerResult
	if status == wire.WorkerStatusComplete {
		res = completeHistoryResult(private)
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

func (e *workerHistoryTestEnv) settleHistoryRound(t *testing.T, jobID, resultID, checkpointID string, private wire.WorkerChangeReport) {
	ctx := t.Context()
	t.Helper()
	now := timelayout.Format(time.Now().UTC())
	_, err := e.sqlDB.ExecContext(ctx, `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, ?, 'complete', ?)`, resultID, jobID, now)
	testutil.FailErr(t, "insert result "+resultID, err)
	raw, err := json.Marshal(completeHistoryResult(private))
	testutil.FailErr(t, "encode result "+resultID, err)
	_, err = e.sqlDB.ExecContext(ctx, `UPDATE worker_jobs SET status = 'complete', result_json = ? WHERE id = ?`, string(raw), jobID)
	testutil.FailErr(t, "complete "+jobID, err)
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
	env.enqueueHistoryJob(t, job1, wire.WorkerStatusRunning, private)
	_, err = env.records.AdmitRound(ctx, coord, workerrecords.Op{ID: "admit-1"}, created.WorkerID, workerrecords.RoundSpec{
		JobID:           job1,
		ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit round 1", err)
	env.settleHistoryRound(t, job1, res1, "cp-1", private)
	_, err = env.records.SetChange(ctx, coord, workerrecords.Op{ID: "shelve-1"}, res1, workerrecords.Change{
		State:        workerrecords.ChangeShelved,
		ShelveReason: "defer until API freeze",
	})
	testutil.FailErr(t, "shelve round 1", err)

	job2 := uuid.NewString()
	res2 := uuid.NewString()
	env.enqueueHistoryJob(t, job2, wire.WorkerStatusRunning, private)
	started2, err := env.records.AdmitRound(ctx, coord, workerrecords.Op{ID: "start-2"}, created.WorkerID, workerrecords.RoundSpec{
		JobID:           job2,
		StartedBy:       wire.WorkerRoundStartedByInstruction,
		ExecutionTarget: "local",
		Instruction:     "Add jitter to the retry timer",
	})
	testutil.FailErr(t, "start round 2", err)
	env.settleMessages(t, child, workerrecords.MessageOutcomes{Presented: []workerrecords.MessageRef{{WorkerID: created.WorkerID, Seq: started2.InstructionSeq}}}, "resp-r2")
	notApplied, err := env.records.AppendMessage(ctx, coord, workerrecords.Op{ID: "msg-late"}, created.WorkerID, workerrecords.MessageSpec{Body: "Late note arriving as round 2 settled"})
	testutil.FailErr(t, "append late instruction", err)
	env.settleHistoryRound(t, job2, res2, "", private)

	job3 := uuid.NewString()
	env.enqueueHistoryJob(t, job3, wire.WorkerStatusRunning, private)
	started3, err := env.records.AdmitRound(ctx, coord, workerrecords.Op{ID: "start-3"}, created.WorkerID, workerrecords.RoundSpec{
		JobID:           job3,
		StartedBy:       wire.WorkerRoundStartedByInstruction,
		ExecutionTarget: "local",
		Instruction:     "Verify zero-duration floor",
		Goal:            "Fix retry backoff and its zero-duration floor",
	})
	testutil.FailErr(t, "start round 3", err)
	env.settleMessages(t, child, workerrecords.MessageOutcomes{Presented: []workerrecords.MessageRef{{WorkerID: created.WorkerID, Seq: started3.InstructionSeq}}}, "resp-r3")
	queued, err := env.records.AppendMessage(ctx, coord, workerrecords.Op{ID: "msg-queued"}, created.WorkerID, workerrecords.MessageSpec{Body: "Also check negative duration inputs"})
	testutil.FailErr(t, "append queued instruction", err)
	wmsg, err := env.records.AppendMessage(ctx, child, workerrecords.Op{ID: "msg-worker"}, created.WorkerID, workerrecords.MessageSpec{Body: "Found negative duration input in caller test", NeedsReply: true})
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

	// An accounted round without changes is read only when projecting the page.
	_, err = env.records.AccountResult(ctx, coord, workerrecords.Op{ID: "account-2"}, res2)
	testutil.FailErr(t, "account round 2", err)
	_, err = env.sqlDB.ExecContext(ctx, "UPDATE worker_jobs SET merge_status = 'invalid' WHERE id = ?", job2)
	testutil.FailErr(t, "damage round 2", err)
	failed, _ := env.getHistory(t, url.Values{
		"project_id": {env.projectID},
		"session_id": {env.sessionID},
		"worker":     {created.WorkerID},
	})
	if failed.Code != http.StatusInternalServerError {
		t.Fatalf("history with an unreadable round returned %d", failed.Code)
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
			SourceCall: wire.WorkerSourceCall{ID: "call-r1"}, AgentType: "implementer", Status: wire.WorkerStatusRunning,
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

func (env *workerHistoryTestEnv) settleMessages(t *testing.T, reader workerrecords.Actor, outcomes workerrecords.MessageOutcomes, ref string) {
	t.Helper()
	_, err := env.records.Messages.RecordOutcomes(t.Context(), reader, outcomes, ref)
	testutil.FailErr(t, "settle messages", err)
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

func (e *workerHistoryTestEnv) boardRow(t *testing.T, workerID string) wire.BoardWorker {
	t.Helper()
	roster := workerroster.Source{Reader: workerops.Reader{Records: e.records, Jobs: e.tasks}}
	rows, err := roster.Board(t.Context(), e.sessionID)
	testutil.FailErr(t, "board", err)
	for _, row := range rows {
		if row.WorkerID == workerID {
			return row
		}
	}
	t.Fatalf("worker %s missing from board", workerID)
	return wire.BoardWorker{}
}

func TestWorkerHistoryWireMatchesStoreInvariantI13(t *testing.T) {
	ctx := t.Context()
	env := newWorkerHistoryTestEnv(t)
	coord := workerrecords.Actor{SessionID: env.sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: env.sessionID}
	child := workerrecords.Actor{SessionID: env.childID, Role: workerrecords.RoleWorker, PrincipalID: env.childID}

	created, err := env.records.CreateWorker(ctx, coord, workerrecords.Op{ID: "i13-create"}, workerrecords.WorkerSpec{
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
	assertWireMatchesStore := func(step string) {
		t.Helper()
		assertWorkerHistoryWireMatchesStore(t, env, coord, created.WorkerID, step)
	}

	rev0 := env.boardRow(t, created.WorkerID).MessageHistoryRevision
	assertWireMatchesStore("initial")

	// 1. Round 1 starts with instruction seq 1.
	job1 := uuid.NewString()
	enqueue(job1, wire.WorkerStatusRunning)
	r1, err := env.records.AdmitRound(ctx, coord, workerrecords.Op{ID: "i13-r1"}, created.WorkerID, workerrecords.RoundSpec{
		JobID: job1, ExecutionTarget: "local", Instruction: "First instruction",
	})
	testutil.FailErr(t, "start round 1", err)
	rev1 := env.boardRow(t, created.WorkerID).MessageHistoryRevision
	if rev1 <= rev0 {
		t.Fatalf("arrival did not advance revision: %d -> %d", rev0, rev1)
	}
	assertWireMatchesStore("after start round 1")

	// 2. Worker reads seq 1; repeat read must not advance revision.
	env.settleMessages(t, child, workerrecords.MessageOutcomes{Presented: []workerrecords.MessageRef{{WorkerID: created.WorkerID, Seq: r1.InstructionSeq}}}, "resp-1")
	rev2 := env.boardRow(t, created.WorkerID).MessageHistoryRevision
	if rev2 <= rev1 {
		t.Fatalf("read did not advance revision: %d -> %d", rev1, rev2)
	}
	env.settleMessages(t, child, workerrecords.MessageOutcomes{Presented: []workerrecords.MessageRef{{WorkerID: created.WorkerID, Seq: r1.InstructionSeq}}}, "resp-1b")
	if revRepeat := env.boardRow(t, created.WorkerID).MessageHistoryRevision; revRepeat != rev2 {
		t.Fatalf("repeat read changed revision: %d -> %d", rev2, revRepeat)
	}
	assertWireMatchesStore("after read seq 1")

	// 3. Mid-round instruction seq 2 arrives unread.
	blockedMsg, err := env.records.AppendMessage(ctx, coord, workerrecords.Op{ID: "i13-msg2"}, created.WorkerID, workerrecords.MessageSpec{
		Body: "Follow-up instruction",
	})
	testutil.FailErr(t, "append msg 2", err)
	rev3 := env.boardRow(t, created.WorkerID).MessageHistoryRevision
	if rev3 <= rev2 {
		t.Fatalf("arrival msg 2 did not advance revision: %d -> %d", rev2, rev3)
	}
	env.settleMessages(t, child, workerrecords.MessageOutcomes{Screened: []workerrecords.MessageRef{{WorkerID: created.WorkerID, Seq: blockedMsg.Seq}}}, "")
	revBlocked := env.boardRow(t, created.WorkerID).MessageHistoryRevision
	if revBlocked <= rev3 {
		t.Fatalf("block did not advance revision: %d -> %d", rev3, revBlocked)
	}
	assertWireMatchesStore("after block msg 2")

	// 4. Mid-round instruction seq 3 arrives unread, round 1 settles, round 2 opens carrying seq 3.
	carriedMsg, err := env.records.AppendMessage(ctx, coord, workerrecords.Op{ID: "i13-msg3"}, created.WorkerID, workerrecords.MessageSpec{
		Body: "Carry into next round",
	})
	testutil.FailErr(t, "append msg 3", err)
	rev4 := env.boardRow(t, created.WorkerID).MessageHistoryRevision
	if rev4 <= revBlocked {
		t.Fatalf("arrival msg 3 did not advance revision: %d -> %d", revBlocked, rev4)
	}
	settle(job1)
	job2 := uuid.NewString()
	enqueue(job2, wire.WorkerStatusRunning)
	_, err = env.records.AdmitRound(ctx, coord, workerrecords.Op{ID: "i13-r2"}, created.WorkerID, workerrecords.RoundSpec{
		JobID: job2, ExecutionTarget: "local", Instruction: "Round 2 instruction",
	})
	testutil.FailErr(t, "start round 2", err)
	openings, err := env.records.Messages.LatestRoundOpenings(ctx, coord, created.WorkerID)
	testutil.FailErr(t, "read openings", err)
	if got := openings[carriedMsg.Seq]; got != 2 {
		t.Fatalf("message %d opened round %d, want 2", carriedMsg.Seq, got)
	}
	rev5 := env.boardRow(t, created.WorkerID).MessageHistoryRevision
	if rev5 <= rev4 {
		t.Fatalf("round 2 + opening did not advance revision: %d -> %d", rev4, rev5)
	}
	assertWireMatchesStore("after carried opening")

	// 5. Worker sends message with needs_reply=true; board reflects unread_message_count=1, replies_waiting=1.
	wAsk, err := env.records.AppendMessage(ctx, child, workerrecords.Op{ID: "i13-wask"}, created.WorkerID, workerrecords.MessageSpec{
		Body: "Need answer on API shape", NeedsReply: true,
	})
	testutil.FailErr(t, "worker needs_reply", err)
	rowAsk := env.boardRow(t, created.WorkerID)
	if rowAsk.UnreadMessageCount != 1 || rowAsk.RepliesWaiting != 1 || rowAsk.MessageHistoryRevision <= rev5 {
		t.Fatalf("board after worker ask = %+v (prev rev %d)", rowAsk, rev5)
	}
	assertWireMatchesStore("after worker ask")

	// 6. Coordinator reads wAsk: unread drops to 0, replies_waiting stays 1, revision advances.
	env.settleMessages(t, coord, workerrecords.MessageOutcomes{Queried: []workerrecords.MessageRef{{WorkerID: created.WorkerID, Seq: wAsk.Seq}}}, "q-1")
	rowRead := env.boardRow(t, created.WorkerID)
	if rowRead.UnreadMessageCount != 0 || rowRead.RepliesWaiting != 1 || rowRead.MessageHistoryRevision <= rowAsk.MessageHistoryRevision {
		t.Fatalf("board after coord read = %+v (prev rev %d)", rowRead, rowAsk.MessageHistoryRevision)
	}
	assertWireMatchesStore("after coord read")

	// 7. Coordinator answers wAsk: replies_waiting drops to 0, reply_state becomes answered, revision advances.
	_, err = env.records.AppendMessage(ctx, coord, workerrecords.Op{ID: "i13-answer"}, created.WorkerID, workerrecords.MessageSpec{
		Body: "Use snake_case", ReplyTo: []int64{wAsk.Seq},
	})
	testutil.FailErr(t, "coord answer", err)
	rowAnswered := env.boardRow(t, created.WorkerID)
	if rowAnswered.RepliesWaiting != 0 || rowAnswered.MessageHistoryRevision <= rowRead.MessageHistoryRevision {
		t.Fatalf("board after coord answer = %+v (prev rev %d)", rowAnswered, rowRead.MessageHistoryRevision)
	}
	assertWireMatchesStore("after coord answer")

	// 8. Second worker question left unanswered, then worker closed -> reply_state becomes ended and revision advances.
	_, err = env.records.AppendMessage(ctx, child, workerrecords.Op{ID: "i13-wask2"}, created.WorkerID, workerrecords.MessageSpec{
		Body: "Another question", NeedsReply: true,
	})
	testutil.FailErr(t, "worker second ask", err)
	revBeforeClose, err := env.records.Messages.HistoryRevision(ctx, coord, created.WorkerID)
	testutil.FailErr(t, "rev before close", err)
	settle(job2)
	_, err = env.records.Close(ctx, coord, workerrecords.Op{ID: "i13-close"}, created.WorkerID, "done")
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
	replyReqs, err := db.New(env.sqlDB).ListWorkerReplyRequestsRange(ctx, db.ListWorkerReplyRequestsRangeParams{WorkerID: workerID, MaxSeq: math.MaxInt64})
	testutil.FailErr(t, step+" reply requests", err)
	replyBySeq := make(map[int64]workerrecords.ReplyState, len(replyReqs))
	for _, r := range replyReqs {
		replyBySeq[r.Seq] = workerrecords.ReplyState(r.State)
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

func TestWorkerHistoryPreservesDamagedRecordIdentity(t *testing.T) {
	ctx := t.Context()
	env := newWorkerHistoryTestEnv(t)
	actor := workerrecords.Actor{SessionID: env.sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: env.sessionID}
	w, err := env.records.CreateWorker(ctx, actor, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{
		Name: "scout", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: env.childID,
	})
	testutil.FailErr(t, "create worker", err)
	_, err = env.sqlDB.ExecContext(ctx, "UPDATE workers SET charter_json='[]' WHERE id=?", w.WorkerID)
	testutil.FailErr(t, "damage charter", err)
	for _, id := range []string{env.childID, w.WorkerID} {
		rec, page := env.getHistory(t, url.Values{
			"project_id": {env.projectID}, "session_id": {env.sessionID}, "worker": {id},
		})
		if rec.Code != http.StatusOK || page.WorkerID != w.WorkerID || page.State != wire.WorkerStateRecovering || page.Reason != wire.WorkerStateReasonInstructionsUnreadable {
			t.Fatalf("history by %s: HTTP %d %+v", id, rec.Code, page)
		}
	}
}
