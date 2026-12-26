package session

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/prompts"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func newClosureGuardManager(t *testing.T, store progress.Store) (*Host, *sessionstore.Repositories) {
	t.Helper()
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load hint registry", err)
	rejectFmt := guidance.NewStaticRejectFormatter(hints)
	mgr, repos := newTestManager(t)
	mgr.SetRejectFormatter(rejectFmt)
	mgr.SetProgressStore(store)
	mgr.SetOARPipeline(testCoordinatorPreInvokePipeline(t), oar.NewRenderer(rejectFmt, nil))
	return mgr, repos
}

func seedPresentedWorkerResult(t *testing.T, repos *sessionstore.Repositories, rootID, workerName, jobID, handle string) {
	t.Helper()
	ctx := t.Context()
	db := repos.DB()
	var exists int
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE id = ?`, rootID).Scan(&exists)
	if exists == 0 {
		testdbseed.InsertSession(t, db, rootID, testdbseed.DefaultProjectID)
	}
	childID := "child-" + jobID
	_, err := db.ExecContext(ctx, `INSERT INTO sessions (
		id, project_id, owner_person_id, posture, status, parent_session_id, created_at, activity_at, updated_at, root_session_id
	) VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', ?, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', ?)`,
		childID, testdbseed.DefaultProjectID, rootID, rootID)
	testutil.FailErr(t, "insert child session", err)
	records := workerrecords.New(db)
	actor := workerrecords.Actor{SessionID: rootID, Role: workerrecords.RoleCoordinator, PrincipalID: rootID}
	w, err := records.CreateWorker(ctx, actor, workerrecords.Op{ID: "create-" + jobID}, workerrecords.WorkerSpec{
		Name: workerName, AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: childID,
	})
	testutil.FailErr(t, "create worker", err)
	_, err = db.ExecContext(ctx, `
INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
VALUES (?, ?, ?, ?, 'implementer', 'complete', 'do work', 'do work', '2026-01-01T00:00:00Z');`,
		jobID, testdbseed.DefaultProjectID, rootID, childID)
	testutil.FailErr(t, "insert worker job", err)
	_, err = records.AdmitRound(ctx, actor, workerrecords.Op{ID: "admit-" + jobID}, w.WorkerID, workerrecords.RoundSpec{
		JobID: jobID, ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit round", err)
	_, err = db.ExecContext(ctx, `INSERT INTO worker_results (id, worker_job_id, status, result_json, created_at) VALUES (?, ?, 'complete', '{"status":"complete","summary":"finished"}', '2026-01-01T00:00:01Z')`, handle, jobID)
	testutil.FailErr(t, "insert worker result", err)
	_, err = db.ExecContext(ctx, `UPDATE worker_rounds SET settled_at = '2026-01-01T00:00:01Z' WHERE job_id = ?`, jobID)
	testutil.FailErr(t, "settle worker round", err)
	_, err = db.ExecContext(ctx, `INSERT INTO worker_result_presentations (result_id, notice_id) VALUES (?, ?)`, handle, "notice-"+jobID)
	testutil.FailErr(t, "present worker result", err)
}

func testCoordinatorPreInvokePipeline(t *testing.T) *oar.GuardPipeline {
	t.Helper()
	catalogPath := filepath.Join("..", "..", "config", "packs", "painted-wolf", "platform", "host", "anchors", "catalog.yaml")
	testutil.FailErr(t, "install catalog", anchorcatalog.InstallFile(catalogPath))
	schemaDir := filepath.Join("..", "..", "..", "schemas")
	loader, err := oar.NewLoader(schemaDir)
	testutil.FailErr(t, "oar.NewLoader", err)
	rs, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "oar.LoadStock", err)
	pipeline := oar.NewGuardPipeline(rs, loader, oar.NewCounterStore())
	pipeline.EnableAnchor(oar.AnchorCoordinatorPreInvoke)
	return pipeline
}

func closureGuardPreInvoke(t *testing.T, mgr *Host, sess *api.Session, rootID, tool string) (bool, error) {
	t.Helper()
	snap, err := mgr.RewindRuntime.Progress.Snapshot(t.Context(), rootID)
	testutil.FailErr(t, "snapshot", err)
	rec, err := mgr.Coordinator.ProgressClosure.PresentedReconciliation(t.Context(), rootID)
	testutil.FailErr(t, "reconciliation", err)
	if snap.OpenStepCount() == 0 {
		rec = nil
	}
	reject, blocked, err := mgr.ToolPolicy.Block(t.Context(), oar.AnchorCoordinatorPreInvoke, sess, tool, nil, func(gc *oar.GuardContext) error {
		guard.ObserveProgressReconciliationBeforeDispatch(sess, snap.OpenStepCount(), tool, rec, gc)
		return nil
	})
	if err != nil {
		return false, err
	}
	if blocked {
		if reject != nil {
			return false, reject
		}
		return true, nil
	}
	return false, nil
}

func TestProgressClosureRejectWhenOwedAndNothingClosed(t *testing.T) {
	store := progresstest.New(t, "root-1")
	progresstest.SeedRows(t, store, "root-1",
		progress.RowSpec{Label: "step a", State: "done"},
		progress.RowSpec{Label: "step b"},
		progress.RowSpec{Label: "step c"},
	)
	mgr, repos := newClosureGuardManager(t, store)
	sess := &api.Session{ID: "root-1"}

	seedPresentedWorkerResult(t, repos, "root-1", "first", "job-1", "first#1")
	skip, err := closureGuardPreInvoke(t, mgr, sess, "root-1", "task")
	if err == nil || skip {
		t.Fatalf("skip=%v err=%v", skip, err)
	}
	refusal, ok := guidance.RefusalFromError(err)
	if !ok {
		t.Fatalf("err = %T want a refusal", err)
	}
	if refusal.Code() != policycode.ProgressReconciliationRequired {
		t.Fatalf("refusal code = %q", refusal.Code())
	}
	if !strings.Contains(refusal.Body, "PROGRESS_RECONCILIATION_REQUIRED") {
		t.Fatalf("body = %q", refusal.Body)
	}
	if strings.Contains(refusal.Body, "job-1") {
		t.Fatalf("body = %q names the job", refusal.Body)
	}
}

func TestProgressClosureAccumulatesCompletedWork(t *testing.T) {
	store := progresstest.New(t, "root-1")
	progresstest.SeedRows(t, store, "root-1",
		progress.RowSpec{Label: "step a"},
		progress.RowSpec{Label: "step b"},
	)
	mgr, repos := newClosureGuardManager(t, store)
	seedPresentedWorkerResult(t, repos, "root-1", "first", "job-1", "first#1")
	seedPresentedWorkerResult(t, repos, "root-1", "second", "job-2", "second#1")
	rec, err := mgr.Coordinator.ProgressClosure.Reconciliation(t.Context(), "root-1")
	testutil.FailErr(t, "reconciliation", err)
	if rec == nil || len(rec.Jobs) != 2 || rec.Jobs[0] != "job-1" || rec.Jobs[1] != "job-2" || len(rec.Settled) != 2 {
		t.Fatalf("reconciliation = %+v want job-1 then job-2", rec)
	}
}

func TestProgressClosureRejectBlocksWriteWhenOwed(t *testing.T) {
	store := progresstest.New(t, "root-1")
	progresstest.SeedRows(t, store, "root-1", progress.RowSpec{Label: "step a"})
	mgr, repos := newClosureGuardManager(t, store)
	sess := &api.Session{ID: "root-1"}
	seedPresentedWorkerResult(t, repos, "root-1", "first", "job-1", "first#1")
	skip, err := closureGuardPreInvoke(t, mgr, sess, "root-1", "write")
	if err == nil || skip {
		t.Fatalf("write should reject when owed; skip=%v err=%v", skip, err)
	}
}

func TestProgressClosureRejectAllowsReadWhenOwed(t *testing.T) {
	store := progresstest.New(t, "root-1")
	progresstest.SeedRows(t, store, "root-1", progress.RowSpec{Label: "step a"})
	mgr, repos := newClosureGuardManager(t, store)
	sess := &api.Session{ID: "root-1"}
	seedPresentedWorkerResult(t, repos, "root-1", "first", "job-1", "first#1")
	block, err := closureGuardPreInvoke(t, mgr, sess, "root-1", "read")
	if err != nil || block {
		t.Fatalf("read must allow; block=%v err=%v", block, err)
	}
}

func TestProgressClosureAllowsDispatchAfterAccount(t *testing.T) {
	store := progresstest.New(t, "root-1")
	progresstest.SeedRows(t, store, "root-1",
		progress.RowSpec{Label: "step a", State: "done"},
		progress.RowSpec{Label: "step b"},
	)
	mgr, repos := newClosureGuardManager(t, store)
	sess := &api.Session{ID: "root-1"}
	seedPresentedWorkerResult(t, repos, "root-1", "first", "job-1", "first#1")
	actor := workerrecords.Actor{SessionID: "root-1", Role: workerrecords.RoleCoordinator, PrincipalID: "root-1"}
	_, err := mgr.WorkerRecords.AccountResult(t.Context(), actor, workerrecords.Op{ID: "ack-1"}, "first#1")
	testutil.FailErr(t, "account result", err)

	block, err := closureGuardPreInvoke(t, mgr, sess, "root-1", "task")
	if err != nil || block {
		t.Fatalf("after accounting must allow; block=%v err=%v", block, err)
	}
	if rec, err := mgr.Coordinator.ProgressClosure.Reconciliation(t.Context(), "root-1"); err != nil || rec != nil {
		t.Fatalf("reconciliation should clear after accounting: %+v err=%v", rec, err)
	}
}

func TestProgressClosureRejectSilentWhenNothingOwed(t *testing.T) {
	store := progresstest.New(t, "root-1")
	progresstest.SeedRows(t, store, "root-1", progress.RowSpec{Label: "step a"})
	mgr, _ := newClosureGuardManager(t, store)
	sess := &api.Session{ID: "root-1"}
	block, err := closureGuardPreInvoke(t, mgr, sess, "root-1", "task")
	if err != nil || block {
		t.Fatalf("no owed results must allow; block=%v err=%v", block, err)
	}
}

func TestProgressClosureAllowsWhenNoOpenSteps(t *testing.T) {
	store := progresstest.New(t, "root-1")
	seeded := progresstest.SeedRows(t, store, "root-1",
		progress.RowSpec{Label: "done"},
		progress.RowSpec{Label: "note", State: "optional"},
	)
	progresstest.UpdateRows(t, store, "root-1",
		progress.UpdateRowSpec{ID: seeded.Rows[0].ID, State: progresstest.State("done")},
	)

	mgr, repos := newClosureGuardManager(t, store)
	sess := &api.Session{ID: "root-1"}
	seedPresentedWorkerResult(t, repos, "root-1", "first", "job-1", "first#1")
	block, err := closureGuardPreInvoke(t, mgr, sess, "root-1", "task")
	if err != nil || block {
		t.Fatalf("zero open steps must allow; block=%v err=%v", block, err)
	}
}

func TestProgressClosureRejectSkipsWorkerChild(t *testing.T) {
	store := progresstest.New(t, "root-1")
	progresstest.SeedRows(t, store, "root-1", progress.RowSpec{Label: "step a"})
	mgr, repos := newClosureGuardManager(t, store)
	sess := &api.Session{ID: "child-1", ParentSessionID: "root-1"}
	seedPresentedWorkerResult(t, repos, "root-1", "first", "job-1", "first#1")
	block, err := closureGuardPreInvoke(t, mgr, sess, "root-1", "task")
	if err != nil || block {
		t.Fatalf("worker child must allow; block=%v err=%v", block, err)
	}
}

func TestProgressClosureRowEditsDoNotClearWithoutHandleAck(t *testing.T) {
	store := progresstest.New(t, "root-1")
	seeded := progresstest.SeedRows(t, store, "root-1",
		progress.RowSpec{Label: "step a"},
		progress.RowSpec{Label: "step b"},
	)
	mgr, repos := newClosureGuardManager(t, store)
	seedPresentedWorkerResult(t, repos, "root-1", "first", "job-1", "first#1")

	progresstest.UpdateRows(t, store, "root-1",
		progress.UpdateRowSpec{ID: seeded.Rows[0].ID, State: progresstest.State("done")},
		progress.UpdateRowSpec{ID: seeded.Rows[1].ID, Label: progresstest.Label("step b — waiting on rerun")},
	)
	rec, err := mgr.Coordinator.ProgressClosure.Reconciliation(t.Context(), "root-1")
	testutil.FailErr(t, "reconciliation", err)
	if rec == nil || len(rec.Jobs) != 1 {
		t.Fatalf("row edits consumed a worker finish without acknowledge_results: %+v", rec)
	}
}
