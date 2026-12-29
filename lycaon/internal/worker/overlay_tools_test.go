package worker

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/session/progressclosure"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/oartest"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestFormatOverlayPromoteHostContentPrefix(t *testing.T) {
	out := api.WorkerMergeResult{
		JobID:        "job-a",
		ResultHandle: "result-a",
		Mode:         "merge",
		Status:       api.WorkerMergeStatusMerged,
	}
	content, err := formatOverlayPromoteHostContent(context.Background(), "job-a", out, nil)
	if err != nil {
		t.Fatalf("formatOverlayPromoteHostContent: %v", err)
	}
	if !strings.HasPrefix(content, hostmarker.OverlayPromoteEventPrefix) {
		t.Fatalf("content = %q want host promote prefix", content)
	}
	if !strings.Contains(content, `"result_handle":"result-a"`) || strings.Contains(content, "job-a") {
		t.Fatalf("content = %q want the result handle and no job", content)
	}
}

func TestFormatOverlayPromoteHostContentRejectPayload(t *testing.T) {
	out := api.WorkerMergeResult{
		JobID:        "job-conflict",
		ResultHandle: "result-conflict",
		Conflicts:    []api.WorkerMergeConflict{{Path: "a.go"}},
	}
	content, err := formatOverlayPromoteHostContent(context.Background(), "job-conflict", out,
		errors.New("Rejected: overlay\nCode: OVERLAY_PROMOTE_CONFLICT"))
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.HasPrefix(content, hostmarker.OverlayPromoteEventPrefix) {
		t.Fatalf("content = %q want host promote prefix on reject payload", content)
	}
	if !strings.Contains(content, `"result_handle":"result-conflict"`) || strings.Contains(content, `"job_id"`) {
		t.Fatalf("content = %q want merge JSON payload by handle", content)
	}
}

func TestFormatOverlayPromoteHostContentEmptyPayloadOnBareReject(t *testing.T) {
	content, err := formatOverlayPromoteHostContent(context.Background(), "", api.WorkerMergeResult{},
		errors.New("Rejected: missing\nCode: OVERLAY_PROMOTE_NOT_FOUND"))
	if err == nil {
		t.Fatal("expected error")
	}
	if content != "" {
		t.Fatalf("content = %q want empty", content)
	}
}

func TestFormatOverlayPromoteHostContentRecipientAuthority(t *testing.T) {
	out := api.WorkerMergeResult{
		JobID:        "job-a",
		ResultHandle: "result-a",
		Status:       api.WorkerMergeStatusMerged,
		Rebased: []api.OverlayRebaseOutcome{{
			OverlayID: "result-b",
			Status:    api.WorkerMergeStatusRebasing,
			Conflicts: []string{"pkg/main.go"},
		}},
	}

	withoutReach, err := formatOverlayPromoteHostContent(context.Background(), "result-a", out, nil)
	if err != nil {
		t.Fatalf("formatOverlayPromoteHostContent without reach: %v", err)
	}
	if !strings.Contains(withoutReach, "Code: OVERLAY_REBASE_CONFLICT") || !strings.Contains(withoutReach, "`pkg/main.go`") {
		t.Fatalf("missing conflict occurrence details:\n%s", withoutReach)
	}
	if strings.Contains(withoutReach, "`preview_overlay`") || strings.Contains(withoutReach, "`promote_overlay`") || strings.Contains(withoutReach, "`instruct_worker`") {
		t.Fatalf("unestablished context leaked stock tool instructions:\n%s", withoutReach)
	}

	admittedCtx := toolreach.WithRequest(t.Context(), promptstest.StockToolReach(t, "preview_overlay"))
	withPreview, err := formatOverlayPromoteHostContent(admittedCtx, "result-a", out, nil)
	if err != nil {
		t.Fatalf("formatOverlayPromoteHostContent with preview reach: %v", err)
	}
	if !strings.Contains(withPreview, "`preview_overlay`") || strings.Contains(withPreview, "`promote_overlay`") {
		t.Fatalf("admitted reach did not match rendered instructions:\n%s", withPreview)
	}
}

// lookupLimitedQueue serves its task for the first reads only, so a job can
// vanish between the lookup that picks the promote lock and the reread under it.
type lookupLimitedQueue struct {
	task  api.WorkerTask
	reads int
	limit int
}

func (q *lookupLimitedQueue) Get(string) (*api.WorkerTask, bool) {
	q.reads++
	if q.reads > q.limit {
		return nil, false
	}
	task := q.task
	return &task, true
}

// Every overlay operation refuses a job it cannot find, one that disappears
// under the promote lock, and one another session owns, with that typed code.
func TestOverlayOperationsRefuseJobsTheyCannotAct(t *testing.T) {
	t.Parallel()
	const session = "sess-owner"
	operations := map[string]func(context.Context, *MergeService, string) error{
		"preview": func(ctx context.Context, s *MergeService, id string) error {
			_, err := s.PreviewForSession(ctx, session, id, "", nil)
			return err
		},
		"promote": func(ctx context.Context, s *MergeService, id string) error {
			_, err := s.PromoteOverlay(ctx, session, id, api.PromoteOverlayInput{})
			return err
		},
		"reject": func(ctx context.Context, s *MergeService, id string) error {
			_, err := s.RejectOverlay(ctx, session, id, "")
			return err
		},
		"rebase": func(ctx context.Context, s *MergeService, id string) error {
			_, err := s.RebaseChildren(ctx, session, id)
			return err
		},
	}
	states := []struct {
		name   string
		owner  string
		limit  int
		status api.WorkerMergeStatus
		want   policycode.Code
	}{
		{name: "absent", owner: session, limit: 0, want: policycode.OverlayPromoteNotFound},
		{name: "vanished under the lock", owner: session, limit: 1, want: policycode.OverlayPromoteNotFound},
		{name: "another session", owner: "sess-other", limit: 3, want: policycode.OverlayPromoteSessionMismatch},
	}
	for opName, op := range operations {
		for _, state := range states {
			queue := &lookupLimitedQueue{limit: state.limit, task: api.WorkerTask{
				ID: "job-1", ParentSessionID: state.owner, WorkspacePath: t.TempDir(),
				MergeStatus: api.WorkerMergeStatusPending,
			}}
			svc := &MergeService{Queue: queue, DataDir: t.TempDir()}
			err := op(t.Context(), svc, "job-1")
			if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != state.want {
				t.Fatalf("%s of a job %s = %v, want %s", opName, state.name, err, state.want)
			}
		}
		if opName == "rebase" {
			continue
		}
		err := op(t.Context(), &MergeService{Queue: &lookupLimitedQueue{}}, " ")
		if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.OverlayPromoteNotFound {
			t.Fatalf("%s without an overlay id = %v, want %s", opName, err, policycode.OverlayPromoteNotFound)
		}
	}
}

func TestPreviewRefusesAnOverlayThatIsNotPending(t *testing.T) {
	t.Parallel()
	queue := &lookupLimitedQueue{limit: 2, task: api.WorkerTask{
		ID: "job-1", ParentSessionID: "sess", WorkspacePath: t.TempDir(), WorkerFolders: api.WorkerFolders{WorkspaceRoot: t.TempDir()},
		MergeStatus: api.WorkerMergeStatusMerged,
	}}
	_, err := (&MergeService{Queue: queue, DataDir: t.TempDir()}).PreviewForSession(t.Context(), "sess", "job-1", "", nil)
	if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.OverlayPromoteNotPending {
		t.Fatalf("preview of a merged overlay = %v, want %s", err, policycode.OverlayPromoteNotPending)
	}
}

func TestRejectOverlayReleasesLaterRoundsAndAdmitsStart(t *testing.T) {
	t.Run("two_rounds_on_one_worker", func(t *testing.T) {
		f := newWorkerToolsFixture(t)
		testdbseed.InsertWorkflowRun(t, f.db, "run-coord", "coord", testdbseed.DefaultProjectID)
		progStore := progress.NewSQLStore(f.db, store.NewSQL(f.db))
		_, err := progStore.Apply(t.Context(), "coord", progress.Mutation{
			Replace: []progress.RowSpec{{Label: "Deliver"}},
		}, progress.ApplyOptions{})
		testutil.FailErr(t, "seed progress row", err)

		closure := progressclosure.New(f.records)
		closure.SetProgress(progStore)
		closure.SetNames(f.records)
		merge := &MergeService{
			Queue:     f.queue.reads,
			Branches:  f.queue.Branches,
			Store:     f.promotions,
			Sessions:  f.queue.reads,
			DataDir:   t.TempDir(),
			Accounted: closure.Release,
		}

		f.deliverWith(t, "job-1", "checkpoint-1")
		f.deliverWith(t, "job-2", "checkpoint-2")
		closure.Arm(t.Context(), "coord", "job-1")
		closure.Arm(t.Context(), "coord", "job-2")
		if got := closure.UnaccountedResults("coord"); len(got) != 2 {
			t.Fatalf("unaccounted results before reject = %+v, want 2", got)
		}

		out, err := merge.RejectOverlay(t.Context(), "coord", "job-1", "wrong approach")
		testutil.FailErr(t, "reject earlier round", err)
		if len(out.Later) != 1 || out.Later[0] != "job-2" {
			t.Fatalf("later rounds rejected = %v, want [job-2]", out.Later)
		}
		if got := closure.UnaccountedResults("coord"); len(got) != 0 {
			t.Fatalf("unaccounted results after reject = %+v, want empty", got)
		}
		baseline, armed := closure.Baseline("coord")
		if armed {
			t.Fatalf("closure remained armed after rejecting both rounds: %+v", baseline)
		}

		pipeline := oartest.NewCoordinatorGuardPipeline(t)
		if pipeline == nil {
			t.Fatal("stock progress guard rules failed to load")
		}
		facts := oar.NewGuardContext()
		guard.ObserveProgressReconciliationBeforeDispatch(&api.Session{ID: "coord"}, 1, "instruct_worker", baseline, armed, facts)
		res, err := pipeline.EvaluateBlock(t.Context(), oar.AnchorCoordinatorPreInvoke, facts)
		testutil.FailErr(t, "evaluate guard after reject", err)
		if res != nil && res.Decision != nil {
			t.Fatalf("guard blocked start after rejecting both rounds: %s", res.Decision.Code)
		}
	})

	t.Run("orphaned_child_stays_latched", func(t *testing.T) {
		f := newWorkerToolsFixture(t)
		testdbseed.InsertWorkflowRun(t, f.db, "run-coord", "coord", testdbseed.DefaultProjectID)
		progStore := progress.NewSQLStore(f.db, store.NewSQL(f.db))
		_, err := progStore.Apply(t.Context(), "coord", progress.Mutation{
			Replace: []progress.RowSpec{{Label: "Deliver"}},
		}, progress.ApplyOptions{})
		testutil.FailErr(t, "seed progress row", err)

		closure := progressclosure.New(f.records)
		closure.SetProgress(progStore)
		closure.SetNames(f.records)
		merge := &MergeService{
			Queue:     f.queue.reads,
			Branches:  f.queue.Branches,
			Store:     f.promotions,
			Sessions:  f.queue.reads,
			DataDir:   t.TempDir(),
			Accounted: closure.Release,
		}

		f.deliverWith(t, "job-1", "checkpoint-1")
		f.deliverWith(t, "job-2", "checkpoint-2")

		now := timelayout.Format(time.Now().UTC())
		_, err = f.db.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
			VALUES ('child-stacked', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'implementer', ?, ?, ?, 'coord', NULL)`,
			testdbseed.DefaultProjectID, now, now, now)
		testutil.FailErr(t, "insert stacked child session", err)
		stackedWorker, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-stacked"}, workerrecords.WorkerSpec{
			Name: "stacked", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: "child-stacked",
		})
		testutil.FailErr(t, "create stacked worker", err)
		testutil.FailErr(t, "insert stacked job", f.queue.store.InsertTask(t.Context(), api.WorkerTask{
			ID: "job-child", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child-stacked",
			AgentType: "implementer", Status: api.WorkerStatusRunning, ExecutionTarget: api.ExecutionTargetLocal,
			Prompt: "follow-up", Brief: "follow-up", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, BaseOverlayID: "job-1"},
		}))
		_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-job-child"}, stackedWorker.WorkerID, workerrecords.RoundSpec{
			JobID: "job-child", ExecutionTarget: "local",
		})
		testutil.FailErr(t, "admit stacked round", err)
		root := filepath.Join(testbaseline.DataDir(t, f.db), "worker-branches", "stacked.1")
		bound, err := f.queue.store.SetWorkerWorkspace(t.Context(), "job-child", root, testbaseline.Durable(t, "root", f.db, "job-child", t.TempDir()))
		if err != nil || !bound {
			t.Fatalf("bind stacked workspace: bound=%v err=%v", bound, err)
		}
		report, _ := json.Marshal(api.WorkerResult{Status: "complete", CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"}})
		_, err = f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET status = 'complete', merge_status = 'pending', result_json = ?, completed_at = ? WHERE id = 'job-child'`, string(report), now)
		testutil.FailErr(t, "complete stacked job", err)
		_, err = f.db.ExecContext(t.Context(), `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES ('result-job-child', 'job-child', 'complete', ?)`, now)
		testutil.FailErr(t, "insert stacked result", err)
		n, err := db.New(f.db).SettleWorkerRoundByJob(t.Context(), db.SettleWorkerRoundByJobParams{
			SettledAt: db.NullString(now), CheckpointID: "checkpoint-child", JobID: "job-child",
		})
		if err != nil || n != 1 {
			t.Fatalf("settle stacked round: n=%d err=%v", n, err)
		}

		closure.Arm(t.Context(), "coord", "job-1")
		closure.Arm(t.Context(), "coord", "job-2")
		closure.Arm(t.Context(), "coord", "job-child")

		out, err := merge.RejectOverlay(t.Context(), "coord", "job-1", "wrong approach")
		testutil.FailErr(t, "reject with stacked child", err)
		if len(out.Later) != 1 || out.Later[0] != "job-2" || len(out.Orphaned) != 1 || out.Orphaned[0] != "job-child" {
			t.Fatalf("reject outcome = %+v, want later=[job-2] orphaned=[job-child]", out)
		}

		got := closure.UnaccountedResults("coord")
		if len(got) != 1 || got[0].Handle != "result-job-child" {
			t.Fatalf("unaccounted results after reject = %+v, want only result-job-child", got)
		}
		baseline, armed := closure.Baseline("coord")
		if !armed {
			t.Fatal("orphaned child was released despite having no durable accounting")
		}
		pipeline := oartest.NewCoordinatorGuardPipeline(t)
		if pipeline == nil {
			t.Fatal("stock progress guard rules failed to load")
		}
		facts := oar.NewGuardContext()
		guard.ObserveProgressReconciliationBeforeDispatch(&api.Session{ID: "coord"}, 1, "instruct_worker", baseline, armed, facts)
		res, err := pipeline.EvaluateBlock(t.Context(), oar.AnchorCoordinatorPreInvoke, facts)
		testutil.FailErr(t, "evaluate guard with orphaned child", err)
		if res == nil || res.Decision == nil || res.Decision.Code != policycode.ProgressReconciliationRequired {
			t.Fatalf("guard decision with orphaned child = %+v, want %s", res, policycode.ProgressReconciliationRequired)
		}
	})
}
