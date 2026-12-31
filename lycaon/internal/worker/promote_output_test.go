package worker_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/session/progressclosure"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/oartest"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPreviewForSessionHunksOmitsFullBodies(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	branch := filepath.Join(dir, settingsoverlay.DirName(), "overlays", "job-hunks")
	testutil.FailErr(t, "MkdirAll", os.MkdirAll(branch, 0o755))
	testutil.FailErr(t, "WriteFile", os.WriteFile(filepath.Join(branch, "d.go"), []byte("branch\n"), 0o644))
	testutil.FailErr(t, "WriteFile", os.WriteFile(filepath.Join(dir, "d.go"), []byte("primary-changed\n"), 0o644))

	task := &api.WorkerTask{
		ID:                    "job-hunks",
		ParentSessionID:       "parent-1",
		ProjectID:             testdbseed.DefaultProjectID,
		WorkspacePath:         dir,
		WorkerFolders:         testbaseline.Folders(t, branch),
		MergeStatus:           api.WorkerMergeStatusPending,
		Scope:                 &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"d.go"}},
		WorkspaceBaselinePath: testbaseline.FromFiles(t, "root", map[string]testbaseline.File{"d.go": {Content: "original\n"}}),
		Status:                api.WorkerStatusComplete,
	}
	testbaseline.RecordBranch(t, "root", task.WorkspacePath, task.WorkspaceRoot)
	svc := &worker.MergeService{
		Queue: &mergeQueueStub{task: task}, Branches: &mergeQueueStub{task: task},
		Reject: mergeRejectFmt(t),
	}
	out, err := svc.PreviewForSession(ctx, "parent-1", "job-hunks", "hunks", []string{"d.go"})
	testutil.FailErr(t, "PreviewForSession hunks", err)
	if len(out.Conflicts) != 1 {
		t.Fatalf("conflicts=%v", out.Conflicts)
	}
	c := out.Conflicts[0]
	if c.Base != "" || c.Primary != "" || c.Branch != "" {
		t.Fatalf("expected hunks-only conflict payload, got base=%q primary=%q branch=%q", c.Base, c.Primary, c.Branch)
	}
	if c.BranchDelta == "" {
		t.Fatal("expected branch_delta on hunks detail")
	}
	if len(out.PathStatus) == 0 || out.PathStatus[0].Status != api.WorkerPromotePathOutcomeConflict {
		t.Fatalf("path_status=%v", out.PathStatus)
	}
	if out.PathStatus[0].ConflictTier == "" {
		t.Fatal("expected conflict_tier on path_status")
	}
	if len(out.ConflictDigest) != 1 || out.ConflictDigest[0].BranchDelta == "" {
		t.Fatalf("conflict_digest=%v", out.ConflictDigest)
	}
}

func TestPreviewForSessionIncludesOverlayIntent(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	branch := filepath.Join(dir, settingsoverlay.DirName(), "overlays", "job-intent")
	testutil.FailErr(t, "MkdirAll", os.MkdirAll(branch, 0o755))
	testutil.FailErr(t, "WriteFile", os.WriteFile(filepath.Join(branch, "d.go"), []byte("branch\n"), 0o644))
	testutil.FailErr(t, "WriteFile", os.WriteFile(filepath.Join(dir, "d.go"), []byte("primary\n"), 0o644))

	task := &api.WorkerTask{
		ID:                    "job-intent",
		ParentSessionID:       "parent-1",
		ProjectID:             testdbseed.DefaultProjectID,
		WorkspacePath:         dir,
		WorkerFolders:         testbaseline.Folders(t, branch),
		MergeStatus:           api.WorkerMergeStatusPending,
		Scope:                 &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"d.go"}},
		WorkspaceBaselinePath: testbaseline.FromFiles(t, "root", map[string]testbaseline.File{"d.go": {Content: "base\n"}}),
		Status:                api.WorkerStatusComplete,
		Result:                &api.WorkerResult{Summary: "Add who/uname builtins"},
	}
	testbaseline.RecordBranch(t, "root", task.WorkspacePath, task.WorkspaceRoot)
	svc := &worker.MergeService{
		Queue: &mergeQueueStub{task: task}, Branches: &mergeQueueStub{task: task},
		Reject: mergeRejectFmt(t),
	}
	out, err := svc.PreviewForSession(ctx, "parent-1", "job-intent", "hunks", nil)
	testutil.FailErr(t, "PreviewForSession intent", err)
	if out.OverlayIntent == nil || out.OverlayIntent.Summary != "Add who/uname builtins" {
		t.Fatalf("overlay_intent=%v", out.OverlayIntent)
	}
	if len(out.OverlayIntent.ScopePaths) != 1 || out.OverlayIntent.ScopePaths[0] != "d.go" {
		t.Fatalf("scope_paths=%v", out.OverlayIntent.ScopePaths)
	}
}

func TestPreviewForSessionFullIncludesBodies(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	branch := filepath.Join(dir, settingsoverlay.DirName(), "overlays", "job-full")
	testutil.FailErr(t, "MkdirAll", os.MkdirAll(branch, 0o755))
	testutil.FailErr(t, "WriteFile", os.WriteFile(filepath.Join(branch, "d.go"), []byte("branch\n"), 0o644))
	testutil.FailErr(t, "WriteFile", os.WriteFile(filepath.Join(dir, "d.go"), []byte("primary-changed\n"), 0o644))

	task := &api.WorkerTask{
		ID:                    "job-full",
		ParentSessionID:       "parent-1",
		ProjectID:             testdbseed.DefaultProjectID,
		WorkspacePath:         dir,
		WorkerFolders:         testbaseline.Folders(t, branch),
		MergeStatus:           api.WorkerMergeStatusPending,
		Scope:                 &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"d.go"}},
		WorkspaceBaselinePath: testbaseline.FromFiles(t, "root", map[string]testbaseline.File{"d.go": {Content: "original\n"}}),
		Status:                api.WorkerStatusComplete,
	}
	testbaseline.RecordBranch(t, "root", task.WorkspacePath, task.WorkspaceRoot)
	svc := &worker.MergeService{
		Queue: &mergeQueueStub{task: task}, Branches: &mergeQueueStub{task: task},
		Reject: mergeRejectFmt(t),
	}
	out, err := svc.PreviewForSession(ctx, "parent-1", "job-full", "full", []string{"d.go"})
	testutil.FailErr(t, "PreviewForSession full", err)
	if len(out.Conflicts) != 1 {
		t.Fatalf("conflicts=%v", out.Conflicts)
	}
	c := out.Conflicts[0]
	if c.Primary == "" || c.Branch == "" {
		t.Fatalf("expected full bodies primary=%q branch=%q", c.Primary, c.Branch)
	}
}

type rejectReleaseFixture struct {
	database      *db.Store
	store         *worker.SQLStore
	records       *workerrecords.Store
	closure       *progressclosure.Service
	merge         *worker.MergeService
	coord         workerrecords.Actor
	workerID      string
	cpStore       *checkpoint.Store
	cpStoreDir    string
	lastByWorker  map[string]string
	cpByJob       map[string]string
}

func newRejectReleaseFixture(t *testing.T) *rejectReleaseFixture {
	t.Helper()
	database := testdbfixture.Open(t, "reject-release.db")
	testdbseed.InsertSession(t, database, "coord", testdbseed.DefaultProjectID)
	testdbseed.InsertWorkflowRun(t, database, "run-coord", "coord", testdbseed.DefaultProjectID)
	testdbseed.InsertProjectRootWithID(t, database, testdbseed.DefaultProjectID, "root-id", t.TempDir())
	progStore := progress.NewSQLStore(database, sessionstore.NewSQL(database))
	_, err := progStore.Apply(t.Context(), "coord", progress.Mutation{
		Replace: []progress.RowSpec{{Label: "Deliver"}},
	}, progress.ApplyOptions{})
	testutil.FailErr(t, "seed progress row", err)

	services := worker.NewSQLServices(database, 1)
	records := workerrecords.New(database)
	closure := progressclosure.New(records)
	closure.SetProgress(progStore)
	closure.SetNames(records)
	coord := workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}
	cpStoreDir := filepath.Join(enginepaths.WorkerRecoveryRootUnder(testbaseline.DataDir(t, database)), "checkpoints")
	cpStore, err := checkpoint.NewStore(cpStoreDir)
	testutil.FailErr(t, "open checkpoint store", err)
	f := &rejectReleaseFixture{
		database: database,
		store:    worker.NewSQLStore(database),
		records:  records,
		closure:  closure,
		merge: &worker.MergeService{
			Queue:     services.Tasks,
			Branches:  services.Queue.Branches,
			Store:     services.Promotions,
			Sessions:  services.Tasks,
			DataDir:   t.TempDir(),
			Accounted: closure.Release,
		},
		coord:        coord,
		cpStore:      cpStore,
		cpStoreDir:   cpStoreDir,
		lastByWorker: map[string]string{},
		cpByJob:      map[string]string{},
	}
	f.workerID = f.createWorker(t, "surveyor", "child", workerrecords.ScopeWrite)
	return f
}

func (f *rejectReleaseFixture) createWorker(t *testing.T, name, childSession, scopeMode string) string {
	t.Helper()
	now := timelayout.Format(time.Now().UTC())
	_, err := f.database.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'implementer', ?, ?, ?, 'coord', NULL)`,
		childSession, testdbseed.DefaultProjectID, now, now, now)
	testutil.FailErr(t, "insert child session "+childSession, err)
	w, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-" + name}, workerrecords.WorkerSpec{
		Name: name, AgentType: "implementer", ScopeMode: scopeMode, ChildSessionID: childSession,
	})
	testutil.FailErr(t, "create worker "+name, err)
	return w.WorkerID
}

func (f *rejectReleaseFixture) deliverRound(t *testing.T, workerID, childSession, jobID, cpID, baseOverlayID string) {
	t.Helper()
	var scope *api.TaskScope
	if baseOverlayID != "" {
		scope = &api.TaskScope{Mode: api.TaskScopeModeWrite, BaseOverlayID: baseOverlayID}
	}
	testutil.FailErr(t, "insert job "+jobID, f.store.InsertTask(t.Context(), api.WorkerTask{
		ID: jobID, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: childSession,
		AgentType: "implementer", Status: api.WorkerStatusRunning, ExecutionTarget: api.ExecutionTargetLocal,
		Prompt: "deliver", Brief: "deliver", Scope: scope,
	}))
	_, err := f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-" + jobID}, workerID, workerrecords.RoundSpec{
		JobID: jobID, ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit round "+jobID, err)
	root := filepath.Join(testbaseline.DataDir(t, f.database), "worker-branches", jobID)
	bound, err := f.store.SetWorkerWorkspace(t.Context(), jobID, root, testbaseline.Durable(t, "root", f.database, jobID, t.TempDir()))
	if err != nil || !bound {
		t.Fatalf("bind workspace %s: bound=%v err=%v", jobID, bound, err)
	}
	if cpID != "" {
		var parents []string
		if prev := f.lastByWorker[workerID]; prev != "" {
			parents = append(parents, prev)
		} else if baseOverlayID != "" {
			if baseCP := f.cpByJob[baseOverlayID]; baseCP != "" {
				parents = append(parents, baseCP)
			}
		}
		testutil.FailErr(t, "publish checkpoint "+cpID, f.cpStore.PublishComposedManifest(t.Context(), checkpoint.Manifest{
			FormatVersion: checkpoint.FormatVersion, CheckpointID: cpID, WorkerID: workerID,
			ParentCheckpoints: parents,
		}, nil))
		testutil.FailErr(t, "write job meta "+jobID, workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(root), workspace.JobMeta{
			Roots:                     []workspace.JobMetaRoot{{ID: "root", Path: t.TempDir(), Label: "root", IsPrimary: true}},
			CheckpointStoreDir:        f.cpStoreDir,
			LastPublishedCheckpointID: cpID,
		}))
		f.lastByWorker[workerID] = cpID
		f.cpByJob[jobID] = cpID
	}
	report, _ := json.Marshal(api.WorkerResult{Status: "complete", CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"}})
	now := timelayout.Format(time.Now().UTC())
	_, err = f.database.ExecContext(t.Context(), `UPDATE worker_jobs SET status = 'complete', merge_status = 'pending', result_json = ?, completed_at = ? WHERE id = ?`, string(report), now, jobID)
	testutil.FailErr(t, "complete job "+jobID, err)
	_, err = f.database.ExecContext(t.Context(), `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, ?, 'complete', ?)`, "result-"+jobID, jobID, now)
	testutil.FailErr(t, "insert result "+jobID, err)
	n, err := db.New(f.database).SettleWorkerRoundByJob(t.Context(), db.SettleWorkerRoundByJobParams{
		SettledAt: db.NullString(now), CheckpointID: cpID, JobID: jobID,
	})
	if err != nil || n != 1 {
		t.Fatalf("settle round %s: n=%d err=%v", jobID, n, err)
	}
}

func TestRejectOverlayReleasesLaterRoundsAndAdmitsStart(t *testing.T) {
	t.Run("two_rounds_on_one_worker", func(t *testing.T) {
		f := newRejectReleaseFixture(t)
		f.deliverRound(t, f.workerID, "child", "job-1", "checkpoint-1", "")
		f.deliverRound(t, f.workerID, "child", "job-2", "checkpoint-2", "")
		f.closure.Arm(t.Context(), "coord", "job-1")
		f.closure.Arm(t.Context(), "coord", "job-2")
		if got := f.closure.UnaccountedResults("coord"); len(got) != 2 {
			t.Fatalf("unaccounted results before reject = %+v, want 2", got)
		}

		out, err := f.merge.RejectOverlay(t.Context(), "coord", "job-1", "wrong approach")
		testutil.FailErr(t, "reject earlier round", err)
		if len(out.Later) != 1 || out.Later[0] != "job-2" {
			t.Fatalf("later rounds rejected = %v, want [job-2]", out.Later)
		}
		if got := f.closure.UnaccountedResults("coord"); len(got) != 0 {
			t.Fatalf("unaccounted results after reject = %+v, want empty", got)
		}
		baseline, armed := f.closure.Baseline("coord")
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
		f := newRejectReleaseFixture(t)
		f.deliverRound(t, f.workerID, "child", "job-1", "checkpoint-1", "")
		f.deliverRound(t, f.workerID, "child", "job-2", "checkpoint-2", "")
		stackedID := f.createWorker(t, "stacked", "child-stacked", workerrecords.ScopeWrite)
		f.deliverRound(t, stackedID, "child-stacked", "job-child", "checkpoint-child", "job-1")

		f.closure.Arm(t.Context(), "coord", "job-1")
		f.closure.Arm(t.Context(), "coord", "job-2")
		f.closure.Arm(t.Context(), "coord", "job-child")

		out, err := f.merge.RejectOverlay(t.Context(), "coord", "job-1", "wrong approach")
		testutil.FailErr(t, "reject with stacked child", err)
		if len(out.Later) != 1 || out.Later[0] != "job-2" || len(out.Orphaned) != 1 || out.Orphaned[0] != "job-child" {
			t.Fatalf("reject outcome = %+v, want later=[job-2] orphaned=[job-child]", out)
		}
		got := f.closure.UnaccountedResults("coord")
		if len(got) != 1 || got[0].Handle != "result-job-child" {
			t.Fatalf("unaccounted results after reject = %+v, want only result-job-child", got)
		}
		baseline, armed := f.closure.Baseline("coord")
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
