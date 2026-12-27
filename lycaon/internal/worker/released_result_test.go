package worker

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestReleasedResultPromotion(t *testing.T) {
	testdbfixture.ReleasedWorkers(t, func(t *testing.T, store *db.Store, projectID string) {
		ctx := t.Context()
		state := testbaseline.DataDir(t, store)
		records := workerrecords.New(store)
		session.SetRoundCheckpoints(records.RoundByJob)
		t.Cleanup(func() { session.SetRoundCheckpoints(nil) })
		mgr := workspace.NewManager(enginepaths.WorkerBranchesRootUnder(state), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
		t.Cleanup(mgr.CloseRecovery)
		services := NewSQLServices(store, 1)
		branches := services.Queue.Branches
		baselines := sourceledger.New(store, filepath.Join(state, "source-content"), sourceledger.Timing{}).Baselines
		branches.SetBaselineStore(baselines)
		branches.SetWorkerWorkspaceManager(earlierFormatBranches{mgr})
		svc := &MergeService{Queue: services.Tasks, Branches: branches, Store: services.Promotions, Workspace: mgr, DataDir: state}
		for _, job := range []string{"waiting", "captured"} {
			t.Run(job, func(t *testing.T) {
				project := t.TempDir()
				task, found, err := services.Tasks.ReadTask(ctx, job)
				testutil.FailErr(t, "load result", err)
				if !found || task.ProjectID != projectID {
					t.Fatalf("job %s = %+v", job, task)
				}
				root := task.WorkspaceRoot
				testutil.FailErr(t, "create branch", os.MkdirAll(root, 0o700))
				testbaseline.RecordBranch(t, "root", project, root)
				baseline := testbaseline.Durable(t, "root", store, job, project)
				baseID, err := workspacebaseline.ID(baseline)
				testutil.FailErr(t, "baseline identity", err)
				name := filepath.Join(root, "answer.txt")
				testutil.FailErr(t, "write worker result", os.WriteFile(name, []byte(job), 0o600))
				var capture any
				if job == "captured" {
					roots := []projectroot.RootRef{{ID: "root", Path: project, IsPrimary: true}}
					overlay, err := baselines.CaptureOverlay(ctx, job, baseline, roots, root)
					testutil.FailErr(t, "capture result", err)
					capture, err = workspacebaseline.ID(overlay.Path)
					testutil.FailErr(t, "capture identity", err)
					testutil.FailErr(t, "later folder contents", os.WriteFile(name, []byte("other worker"), 0o600))
				}
				_, err = store.ExecContext(ctx, `UPDATE worker_jobs SET workspace_path = ?, workspace_baseline_id = ?, workspace_overlay_id = ? WHERE id = ?`, project, baseID, capture, job)
				testutil.FailErr(t, "attach result fixtures", err)
				preview, err := svc.PreviewForSession(ctx, "coord", job, "", nil)
				testutil.FailErr(t, "open pending changes", err)
				if len(preview.Paths) != 1 || preview.Paths[0] != "answer.txt" {
					t.Fatalf("preview %+v", preview)
				}
				out, err := svc.PromoteOverlay(ctx, "coord", job, api.PromoteOverlayInput{})
				testutil.FailErr(t, "promote", err)
				if out.Status != api.WorkerMergeStatusMerged {
					t.Fatalf("promotion %+v", out)
				}
				body, err := os.ReadFile(filepath.Join(project, "answer.txt"))
				testutil.FailErr(t, "read saved answer", err)
				if string(body) != job {
					t.Fatalf("saved %q, want %q", body, job)
				}
				round, ok, err := records.RoundByJob(ctx, job)
				testutil.FailErr(t, "read saved evidence", err)
				if changed := round.Changed(); !ok || changed == nil || !*changed {
					t.Fatalf("saved history = %+v", round)
				}
			})
		}
	})
}
