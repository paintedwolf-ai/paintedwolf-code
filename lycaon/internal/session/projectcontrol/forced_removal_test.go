package projectcontrol

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/testutil"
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
	// merged names the files that each change leaves behind; recorded are the
	// files that were recorded, and recordErr refuses the record.
	merged    map[string][]string
	recorded  []string
	recordErr error
}

func (w *removalWorld) LeftByInterruptedMerge(_ context.Context, id string) ([]string, error) {
	return w.merged[id], nil
}

func (w *removalWorld) record(files []string) error {
	if len(files) == 0 {
		return nil
	}
	w.recorded = append(w.recorded, files...)
	return w.recordErr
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

func (w *removalWorld) GiveUpOverlay(_ context.Context, id, _ string, leaves func([]string) error) (api.OverlayRejectOutcome, error) {
	if err := errors.Join(leaves(w.merged[id]), w.rejectErr); err != nil {
		return api.OverlayRejectOutcome{MergedFiles: w.merged[id]}, err
	}
	w.rejected = append(w.rejected, id)
	closed := append([]string{id}, w.orphaned...)
	for i := range w.tasks {
		if slices.Contains(closed, w.tasks[i].ID) {
			w.tasks[i].MergeStatus = api.WorkerMergeStatusRejected
		}
	}
	return api.OverlayRejectOutcome{OverlayID: id, Orphaned: w.orphaned, MergedFiles: w.merged[id]}, nil
}

func (w *removalWorld) service(t *testing.T) *Service {
	t.Helper()
	for i := range w.tasks {
		w.tasks[i].ParentSessionID, w.tasks[i].WorkspaceRootID = "session", "root"
	}
	s := New(&detachSessions{}, nil, nil, w, w, w, w)
	s.SetProjects(detachProjects{&project.Project{ID: "project", Roots: []project.Root{{ID: "root", Path: t.TempDir(), IsPrimary: true}}}})
	s.SetWorkers(w)
	s.SetWorkerAbort(w)
	s.SetOpenChanges(w)
	return s
}

// The files that a merge leaves changed are recorded before any change closes,
// those of a change that goes with another one too. Unrecorded, nothing closes.
func TestLeftFilesAreRecordedBeforeAChangeCloses(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	t.Cleanup(func() { guidance.SetGuidanceRenderer(nil) })
	refused := errors.New("refused")
	for name, tc := range map[string]struct{ recordErr, rejectErr error }{
		"closed":           {},
		"not recorded":     {recordErr: refused},
		"cannot be closed": {rejectErr: refused},
	} {
		t.Run(name, func(t *testing.T) {
			w := &removalWorld{abortStops: true, orphaned: []string{"child"}, recordErr: tc.recordErr, rejectErr: tc.rejectErr,
				merged: map[string][]string{"base": {"a.txt"}, "child": {"a.txt "}},
				tasks: []api.WorkerTask{
					{ID: "base", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusApplying},
					{ID: "child", Status: api.WorkerStatusComplete, MergeStatus: api.WorkerMergeStatusApplying},
				}}
			s := w.service(t)
			before, err := s.RootDependents(t.Context(), "project", "root")
			testutil.FailErr(t, "list the work", err)
			if got := before.MergedFiles(); !slices.Equal(got, []string{"a.txt", "a.txt "}) {
				t.Fatalf("review merged two distinct filenames: %q", got)
			}
			_, err = s.ForceCancelForRootDetach(t.Context(), "project", "root", before, func(files []string) error {
				if len(w.rejected) > 0 && len(w.recorded) < 2 {
					t.Error("a change closed before its files were recorded")
				}
				return w.record(files)
			})
			if want := cmp.Or(tc.recordErr, tc.rejectErr); !errors.Is(err, want) {
				t.Fatalf("removal = %v; want %v", err, want)
			}
			for _, file := range []string{"a.txt", "a.txt "} {
				if !slices.Contains(w.recorded, file) {
					t.Errorf("recorded = %q; want %s", w.recorded, file)
				}
			}
			if tc.recordErr != nil && len(w.rejected) > 0 {
				t.Errorf("closed = %q without a record", w.rejected)
			}
			if left, inUse := errors.AsType[*StillInUseError](err); inUse && !slices.Equal(left.MergedFiles(), []string{"a.txt", "a.txt "}) {
				t.Errorf("files of what is left = %q; want both", left.MergedFiles())
			}
		})
	}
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
			s := w.service(t)
			before, err := s.RootDependents(t.Context(), "project", "root")
			if err != nil || !before.HasAny() {
				t.Fatalf("dependents = %+v, %v; want the work of the folder", before, err)
			}

			ended, err := s.ForceCancelForRootDetach(t.Context(), "project", "root", before, w.record)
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
