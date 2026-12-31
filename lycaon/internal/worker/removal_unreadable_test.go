package worker

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/projectcontrol"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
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
			"merge_status": "bogus", "completed_at": "not-a-time", "workspace_relpath": "../damaged",
		} {
			t.Run(rootID+"/"+column, func(t *testing.T) {
				f := newLayeredWorkerFixture(t, nil)
				control := removalControl(t, f)
				task := f.claim(t)
				job := f.completeWithChange(t, task, func() {
					testutil.FailErr(t, "edit", os.WriteFile(filepath.Join(task.WorkspaceRoot, "main.go"), []byte("package changed\n"), 0o644))
				})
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
