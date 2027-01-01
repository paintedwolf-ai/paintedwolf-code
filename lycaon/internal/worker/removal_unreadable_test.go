package worker

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/projectcontrol"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type removalProject struct{ project project.Project }

func (p removalProject) Get(context.Context, string) (*project.Project, error) {
	return &p.project, nil
}

func removalControl(t *testing.T, f *layeredWorkerFixture) *projectcontrol.Service {
	t.Helper()
	control := projectcontrol.New(nil, nil, nil, nil, nil, nil, nil, nil)
	control.SetProjects(removalProject{project.Project{
		ID: testdbseed.DefaultProjectID, Roots: []project.Root{{ID: "root-id", Path: f.source, IsPrimary: true}},
	}})
	control.SetWorkers(f.queue.reads)
	control.SetOverlayPromoter(newMergeServiceForFixture(t, f))
	return control
}

func (f *layeredWorkerFixture) damage(t *testing.T, jobID, column, value string) {
	t.Helper()
	_, err := f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET `+column+` = ? WHERE id = ?`, value, jobID)
	testutil.FailErr(t, "damage "+column, err)
}

func TestConfirmedRemovalGivesUpUnreadableChanges(t *testing.T) {
	for _, rootID := range []string{"", "root-id"} {
		for column, value := range map[string]string{
			"merge_status": "bogus", "created_at": "not-a-time", "completed_at": "not-a-time", "workspace_relpath": "../damaged",
		} {
			t.Run(rootID+"/"+column, func(t *testing.T) {
				f := newLayeredWorkerFixture(t, nil)
				control := removalControl(t, f)
				task := f.claim(t)
				job := f.completeWithChange(t, task, func() {
					testutil.FailErr(t, "edit", os.WriteFile(filepath.Join(task.WorkspaceRoot, "main.go"), []byte("package changed\n"), 0o644))
				})
				// A copy that still stands is kept after any decision, so the job holds a cleared one.
				testbaseline.StageCopyEviction(t, f.manager, job.WorkspaceRoot)
				testutil.FailErr(t, "clear the saved folder", f.queue.Branches.EvictBranch(t.Context(), job.WorkspaceRoot))
				f.damage(t, job.ID, column, value)

				list := func() projectcontrol.RootDependents {
					t.Helper()
					var deps projectcontrol.RootDependents
					var err error
					if rootID == "" {
						deps, err = control.ProjectDependents(t.Context(), testdbseed.DefaultProjectID)
					} else {
						deps, err = control.RootDependents(t.Context(), testdbseed.DefaultProjectID, rootID)
					}
					testutil.FailErr(t, "read dependents", err)
					return deps
				}
				merge := newMergeServiceForFixture(t, f)
				if _, err := merge.PromoteOverlay(t.Context(), "", job.ID, api.PromoteOverlayInput{}); err == nil {
					t.Error("landed changes of a job that cannot be read")
				}
				if _, err := merge.RejectOverlay(t.Context(), "", job.ID, "discard"); err == nil {
					t.Error("rejected changes of a job that cannot be read")
				}
				listed := list()
				if len(listed.Overlays) != 1 || !listed.Overlays[0].Unreadable || listed.Overlays[0].Worker == "" {
					t.Fatalf("listed changes = %+v, want the unreadable job with its worker", listed.Overlays)
				}
				if listed.HoldsFolderList() {
					t.Fatal("changes that nobody can decide keep folders from being added")
				}
				var err error
				if rootID == "" {
					err = control.ForceCancelForProjectDelete(t.Context(), testdbseed.DefaultProjectID, listed)
				} else {
					err = control.ForceCancelForRootDetach(t.Context(), testdbseed.DefaultProjectID, rootID, listed, f.source)
				}
				testutil.FailErr(t, "confirmed removal", err)
				if left := list(); left.HasAny() {
					t.Fatalf("left after the confirmed removal = %+v", left)
				}
				names, err := workerrecords.New(f.db).ReferencedBranchNames(t.Context())
				testutil.FailErr(t, "read folder holders", err)
				if _, held := names[job.ID]; held && column != "workspace_relpath" {
					t.Fatal("the job still holds its folder after its changes were given up")
				}
			})
		}
	}
}

func TestDiscardUnreadableRefusesReadableChanges(t *testing.T) {
	f := newLayeredWorkerFixture(t, nil)
	task := f.claim(t)
	job := f.completeWithChange(t, task, func() {
		testutil.FailErr(t, "edit", os.WriteFile(filepath.Join(task.WorkspaceRoot, "main.go"), []byte("package changed\n"), 0o644))
	})
	if err := newMergeServiceForFixture(t, f).DiscardUnreadable(t.Context(), "", job.ID); err == nil {
		t.Fatal("discarded changes that can still be read and decided")
	}
	if got, ok := f.queue.reads.Get(job.ID); !ok || got.MergeStatus != api.WorkerMergeStatusPending {
		t.Fatalf("job after the refusal = %+v, want its changes pending", got)
	}
}

func TestDamagedJobDoesNotKeepWorkersOfItsFolderRunning(t *testing.T) {
	for column, value := range map[string]string{"merge_status": "bogus", "created_at": "not-a-time"} {
		t.Run(column, func(t *testing.T) {
			f := newLayeredWorkerFixture(t, nil)
			healthy, damaged := f.claim(t), f.claim(t)
			f.damage(t, damaged.ID, column, value)
			cancel := &CancelService{Queue: f.queue, Tasks: f.queue.reads}
			testutil.FailErr(t, "stop the folder's workers", cancel.AbortWorkersForRoot(t.Context(), testdbseed.DefaultProjectID, "root-id",
				[]projectroot.RootRef{{ID: "root-id", Path: f.source, IsPrimary: true}}, "folder removed"))
			for _, id := range []string{healthy.ID, damaged.ID} {
				var status string
				testutil.FailErr(t, "read status", f.db.QueryRowContext(t.Context(), `SELECT status FROM worker_jobs WHERE id = ?`, id).Scan(&status))
				if status != string(api.WorkerStatusCanceled) {
					t.Errorf("job %s is %s, want canceled", id, status)
				}
			}
		})
	}
}

func TestDamagedJobDoesNotKeepOtherWorkersFromAStop(t *testing.T) {
	stopRun := func(q *SQLQueue) *RunStopService { return &RunStopService{Queue: q, Tasks: q.reads} }
	for name, stop := range map[string]func(context.Context, *SQLQueue) error{
		"chat": func(ctx context.Context, q *SQLQueue) error {
			return (&CancelService{Queue: q, Tasks: q.reads}).AbortAllWorkers(ctx, "parent", testdbseed.DefaultProjectID, "chat stopped")
		},
		"workflow run": func(ctx context.Context, q *SQLQueue) error {
			return stopRun(q).CancelWorkersByRunID(ctx, "run", "run stopped")
		},
		"requested by the run": func(ctx context.Context, q *SQLQueue) error {
			if err := db.New(q.store.db).RequestWorkflowWorkerCancellation(ctx, db.RequestWorkflowWorkerCancellationParams{
				WorkflowRunID: db.NullString("run"), RequestedAt: db.NullString(timelayout.Format(time.Now().UTC())),
			}); err != nil {
				return err
			}
			return stopRun(q).SettleWorkerCancellationsByRunID(ctx, "run", "run stopped")
		},
	} {
		for column, value := range map[string]string{"merge_status": "bogus", "created_at": "not-a-time"} {
			t.Run(name+"/"+column, func(t *testing.T) {
				q := damagedRunQueue(t, column, value, api.WorkerStatusPending)
				testutil.FailErr(t, "stop", stop(t.Context(), q))
				var left int
				testutil.FailErr(t, "count workers left", q.store.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM worker_jobs WHERE status != 'canceled'`).Scan(&left))
				if left != 0 {
					t.Fatalf("%d workers still active after the stop", left)
				}
			})
		}
	}
}

func TestDamagedJobDoesNotHideOtherWorkersHeldByAPause(t *testing.T) {
	q := damagedRunQueue(t, "created_at", "not-a-time", api.WorkerStatusHeld)
	reported := &poisonRunStopSession{}
	service := &RunStopService{Queue: q, Tasks: q.reads, Holds: reported}
	testutil.FailErr(t, "report the pause", service.ReportWorkersHeldByPause(t.Context(), "run", "pause-1"))
	if len(reported.held) != 3 {
		t.Fatalf("reported workers = %v, want all three", reported.held)
	}
}

// damagedRunQueue holds three workers of one run and chat, the first of them damaged.
func damagedRunQueue(t *testing.T, column, value string, status api.WorkerStatus) *SQLQueue {
	t.Helper()
	q := newTestQueue(t, 1, testdbseed.DefaultProjectID)
	testdbseed.InsertWorkflowRun(t, q.store.db, "run", "parent", testdbseed.DefaultProjectID)
	q.SetWorkflowDomains(&WorkflowDomains{Runs: allowAllWorkflowRuns{}, Tasks: allowAllWorkflowRuns{}})
	for i := range 3 {
		id, err := q.Enqueue(t.Context(), api.WorkerTask{
			Status: status, HoldReason: pauseHold(status), ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID,
			WorkflowRunID: "run", AgentType: "implementer", Prompt: "fixture", Brief: "fixture",
		})
		testutil.FailErr(t, "enqueue worker", err)
		if i == 0 {
			_, err = q.store.db.ExecContext(t.Context(), `UPDATE worker_jobs SET `+column+` = ? WHERE id = ?`, value, id)
			testutil.FailErr(t, "damage "+column, err)
		}
	}
	return q
}
