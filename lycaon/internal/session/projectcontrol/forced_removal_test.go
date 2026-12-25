package projectcontrol

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/pkg/api"
)

// removalWorld holds the workers of a one-folder project.
type removalWorld struct {
	promotionFixture
	tasks []api.WorkerTask
	// left is the merge status that a stopped worker leaves behind.
	left                api.WorkerMergeStatus
	abortErr, rejectErr error
	abortStops          bool
	rejected            []string
	orphaned            []string
}

func (w *removalWorld) List(_ context.Context, _ string, statuses ...api.WorkerStatus) ([]api.WorkerTask, error) {
	var out []api.WorkerTask
	for _, task := range w.tasks {
		if len(statuses) == 0 || slices.Contains(statuses, task.Status) {
			out = append(out, task)
		}
	}
	return out, nil
}

func (w *removalWorld) AbortWorkersForRoot(context.Context, string, string, []projectroot.RootRef, string) error {
	for i := range w.tasks {
		if w.abortStops && w.tasks[i].Status.IsUnsettled() {
			w.tasks[i].Status, w.tasks[i].MergeStatus = api.WorkerStatusCanceled, w.left
		}
	}
	return w.abortErr
}

func (w *removalWorld) AbortWorkersForProject(ctx context.Context, project, _ string) error {
	return w.AbortWorkersForRoot(ctx, project, "", nil, "")
}

func (w *removalWorld) GiveUpOverlay(_ context.Context, id, _ string) (api.OverlayRejectOutcome, error) {
	if w.rejectErr != nil {
		return api.OverlayRejectOutcome{}, w.rejectErr
	}
	w.rejected = append(w.rejected, id)
	closed := append([]string{id}, w.orphaned...)
	for i := range w.tasks {
		if slices.Contains(closed, w.tasks[i].ID) {
			w.tasks[i].MergeStatus = api.WorkerMergeStatusRejected
		}
	}
	return api.OverlayRejectOutcome{OverlayID: id, Orphaned: w.orphaned}, nil
}

// A forced removal succeeds only once nothing uses the folder. Otherwise it
// names what is left.
func TestForcedRemovalEndsWorkOrNamesIt(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	t.Cleanup(func() { guidance.SetGuidanceRenderer(nil) })
	refused := errors.New("refused")
	for _, tc := range []struct {
		name          string
		world         removalWorld
		rejected      []string
		workers, open []string
		err           error
	}{
		{
			name: "a stopped worker leaves a change",
			world: removalWorld{abortStops: true, left: api.WorkerMergeStatusPending,
				tasks: []api.WorkerTask{{ID: "running", Status: api.WorkerStatusRunning}}},
			rejected: []string{"running"},
		},
		{
			name: "a failed worker left a change",
			world: removalWorld{abortStops: true,
				tasks: []api.WorkerTask{{ID: "failed", Status: api.WorkerStatusFailed, MergeStatus: api.WorkerMergeStatusPending}}},
			rejected: []string{"failed"},
		},
		{
			name: "one rejection closes the change built on it",
			world: removalWorld{abortStops: true, orphaned: []string{"child"}, tasks: []api.WorkerTask{
				{ID: "base", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusPending},
				{ID: "child", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusRebasing},
			}},
			rejected: []string{"base"},
		},
		{
			name:    "a worker does not stop",
			world:   removalWorld{tasks: []api.WorkerTask{{ID: "running", Status: api.WorkerStatusRunning}}},
			workers: []string{"running"},
		},
		{
			name: "a change cannot be given up",
			world: removalWorld{abortStops: true, rejectErr: refused,
				tasks: []api.WorkerTask{{ID: "applying", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusApplying}}},
			open: []string{"applying"}, err: refused,
		},
		{
			name: "a stop reports an error",
			world: removalWorld{abortStops: true, abortErr: refused,
				tasks: []api.WorkerTask{{ID: "running", Status: api.WorkerStatusRunning}}},
			err: refused,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &tc.world
			for i := range w.tasks {
				w.tasks[i].ParentSessionID, w.tasks[i].WorkspaceRootID = "session", "root"
			}
			s := New(&detachSessions{}, nil, nil, w, w, w, w)
			s.SetProjects(detachProjects{&project.Project{ID: "project", Roots: []project.Root{{ID: "root", Path: t.TempDir(), IsPrimary: true}}}})
			s.SetWorkers(w)
			s.SetWorkerAbort(w)
			s.SetOpenChanges(w)
			before, err := s.RootDependents(t.Context(), "project", "root")
			if err != nil || !before.HasAny() {
				t.Fatalf("dependents = %+v, %v; want the work of the folder", before, err)
			}

			ended, err := s.ForceCancelForRootDetach(t.Context(), "project", "root", before)
			if !slices.Equal(w.rejected, tc.rejected) {
				t.Errorf("rejected = %v; want %v", w.rejected, tc.rejected)
			}
			left, inUse := errors.AsType[*StillInUseError](err)
			if want := len(tc.workers)+len(tc.open) > 0; inUse != want {
				t.Fatalf("error = %v; still in use = %v, want %v", err, inUse, want)
			}
			cause := err
			if inUse {
				cause = left.Err
			}
			if !errors.Is(cause, tc.err) {
				t.Errorf("cause = %v; want %v", cause, tc.err)
			}
			if inUse {
				var workers, open []string
				for _, worker := range left.Dependents.Workers {
					workers = append(workers, worker.JobID)
				}
				for _, change := range left.Dependents.Overlays {
					open = append(open, change.JobID)
				}
				if !slices.Equal(workers, tc.workers) || !slices.Equal(open, tc.open) {
					t.Errorf("left = %v, %v; want %v, %v", workers, open, tc.workers, tc.open)
				}
			}
			if err != nil {
				return
			}
			if len(ended.Workers) != len(before.Workers) || len(ended.Overlays) == 0 {
				t.Errorf("ended = %+v; want the stopped workers and the changes given up", ended)
			}
		})
	}
}
