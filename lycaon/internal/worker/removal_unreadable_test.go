package worker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/projectcontrol"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
)

type removalProject struct{ project project.Project }

func (p removalProject) Get(context.Context, string) (*project.Project, error) {
	return &p.project, nil
}

// removalFixture has one ended worker round with undecided changes.
type removalFixture struct {
	*retainedLaneFixture
	control *projectcontrol.Service
	jobID   string
}

func newRemovalFixture(t *testing.T) removalFixture {
	t.Helper()
	f := newRetainedLaneFixture(t, map[string][]byte{"main.go": []byte("package main\n")})
	round := f.startRound(t, "job-r1", true)
	testutil.FailErr(t, "edit main.go", os.WriteFile(filepath.Join(round.WorkspaceRoot, "main.go"), []byte("package main\n\nfunc a() {}\n"), 0o644))
	job := f.completeRound(t, round)
	if job.MergeStatus != api.WorkerMergeStatusPending {
		t.Fatalf("merge status = %q, want pending", job.MergeStatus)
	}
	// Rejecting a change needs a chat transcript, which this service does not have.
	control := projectcontrol.New(nil, nil, nil, nil, nil, nil, nil)
	control.SetProjects(removalProject{project.Project{
		ID: testdbseed.DefaultProjectID, Roots: []project.Root{{ID: "root-id", Path: f.source, IsPrimary: true}},
	}})
	control.SetWorkers(f.merge.Queue.(*TaskReads))
	control.SetOpenChanges(f.merge)
	control.SetWorkerNames(f.records.NameByJob)
	return removalFixture{retainedLaneFixture: f, control: control, jobID: job.ID}
}

func (f removalFixture) damage(t *testing.T, column, value string) {
	t.Helper()
	_, err := f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET `+column+` = ? WHERE id = ?`, value, f.jobID)
	testutil.FailErr(t, "damage "+column, err)
}

func (f removalFixture) mergeStatus(t *testing.T) string {
	t.Helper()
	var status string
	testutil.FailErr(t, "read merge status", f.db.QueryRowContext(t.Context(), `SELECT merge_status FROM worker_jobs WHERE id = ?`, f.jobID).Scan(&status))
	return status
}

func (f removalFixture) dependents(t *testing.T, rootID string) projectcontrol.RootDependents {
	t.Helper()
	read := func() (projectcontrol.RootDependents, error) {
		if rootID == "" {
			return f.control.ProjectDependents(t.Context(), testdbseed.DefaultProjectID)
		}
		return f.control.RootDependents(t.Context(), testdbseed.DefaultProjectID, rootID)
	}
	deps, err := read()
	testutil.FailErr(t, "read dependents", err)
	return deps
}

func (f removalFixture) stopWork(t *testing.T, rootID string, confirmed projectcontrol.RootDependents) error {
	t.Helper()
	var err error
	if rootID == "" {
		_, err = f.control.ForceCancelForProjectDelete(t.Context(), testdbseed.DefaultProjectID, confirmed, projectcontrol.ForceCancelHooks{})
	} else {
		_, err = f.control.ForceCancelForRootDetach(t.Context(), testdbseed.DefaultProjectID, rootID, confirmed, projectcontrol.ForceCancelHooks{})
	}
	return err
}

func TestConfirmedRemovalGivesUpTheUnreadableChangesItListed(t *testing.T) {
	for _, removal := range []struct{ name, rootID string }{{"project", ""}, {"folder", "root-id"}} {
		for _, damage := range []struct{ column, value string }{
			{"merge_status", "bogus"},
			{"completed_at", "not-a-time"},
			{"scope_json", `{"mode":123}`},
			{"workspace_roots_json", "{}"},
		} {
			t.Run(removal.name+"/"+damage.column, func(t *testing.T) {
				f := newRemovalFixture(t)
				f.damage(t, damage.column, damage.value)

				listed := f.dependents(t, removal.rootID)
				if len(listed.Overlays) != 1 || !listed.Overlays[0].Unreadable || listed.Overlays[0].Worker != "fixer" {
					t.Fatalf("listed overlays = %+v, want the unreadable job of fixer", listed.Overlays)
				}
				if listed.HoldsFolderList() {
					t.Fatal("a change that nobody can decide keeps the project's folders from being changed")
				}
				testutil.FailErr(t, "confirmed removal", f.stopWork(t, removal.rootID, listed))
				if left := f.dependents(t, removal.rootID); left.HasAny() {
					t.Fatalf("left after the confirmed removal = %+v", left)
				}
				if got := f.mergeStatus(t); got != string(api.WorkerMergeStatusOrphaned) {
					t.Fatalf("merge status = %q, want orphaned", got)
				}
			})
		}
	}
}

func TestRemovalStopsAtUnreadableChangesItDidNotList(t *testing.T) {
	for _, removal := range []struct{ name, rootID string }{{"project", ""}, {"folder", "root-id"}} {
		t.Run(removal.name, func(t *testing.T) {
			f := newRemovalFixture(t)
			confirmed := f.dependents(t, removal.rootID)
			f.damage(t, "merge_status", "bogus")

			err := f.stopWork(t, removal.rootID, confirmed)
			var changed *projectcontrol.StillInUseError
			if !errors.As(err, &changed) || !changed.Unconfirmed {
				t.Fatalf("removal = %v, want a changed list", err)
			}
			if got := changed.Dependents.UnreadableWorkers(); len(got) != 1 || got[0] != "fixer" {
				t.Fatalf("new list names %v, want fixer", got)
			}
			before, err := confirmed.Digest()
			testutil.FailErr(t, "digest of the confirmed list", err)
			after, err := changed.Dependents.Digest()
			testutil.FailErr(t, "digest of the new list", err)
			if before == after {
				t.Fatal("the old confirmation covers the new list")
			}
			if got := f.mergeStatus(t); got != "bogus" {
				t.Fatalf("merge status = %q, want it untouched", got)
			}
		})
	}
}

func TestDiscardUnreadableRefusesReadableChanges(t *testing.T) {
	f := newRemovalFixture(t)
	if err := f.merge.DiscardUnreadable(t.Context(), "", f.jobID); err == nil {
		t.Fatal("gave up changes that can still be read and decided")
	}
	if got := f.mergeStatus(t); got != string(api.WorkerMergeStatusPending) {
		t.Fatalf("merge status = %q, want the changes pending", got)
	}
}

func TestDamagedJobDoesNotKeepOtherWorkersFromAStop(t *testing.T) {
	stopRun := func(q *SQLQueue) *RunStopService { return &RunStopService{Queue: q, Tasks: q.reads} }
	for name, stop := range map[string]func(context.Context, *SQLQueue) error{
		"chat": func(ctx context.Context, q *SQLQueue) error {
			return (&CancelService{Queue: q, Tasks: q.reads}).AbortAllWorkers(ctx, "parent", testdbseed.DefaultProjectID, "chat stopped")
		},
		"folder": func(ctx context.Context, q *SQLQueue) error {
			tasks, err := q.reads.List(ctx, testdbseed.DefaultProjectID)
			if err != nil {
				return err
			}
			var ids []string
			for _, task := range tasks {
				ids = append(ids, task.ID)
			}
			return (&CancelService{Queue: q, Tasks: q.reads}).AbortWorkerJobs(ctx, testdbseed.DefaultProjectID, ids, "folder removed")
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
