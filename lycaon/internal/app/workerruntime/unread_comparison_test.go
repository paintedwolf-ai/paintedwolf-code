package workerruntime

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

// failingRead lets one read of a job fail while a round ends, on a worker that keeps its lane.
func (w *keptWorker) failingRead() *testdbfixture.FailOnce {
	database := w.failableQueue()
	w.engine.Queue.Branches.SetWorkerWorkspaceManager(w.engine.Workspace)
	w.useLanes()
	return database
}

// Whatever cannot be read or moved when a round ends, the round ends, and what it wrote stays held:
// while its worker keeps the workspace, when the workspace is replaced or removed, and after a restart.
func TestARoundEndsAndItsFilesStayHeldWhateverCannotBeRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a closed file")
	}
	closeFile := func(t *testing.T, task *api.WorkerTask) {
		path := filepath.Join(task.WorkspaceRoot, task.ID+".txt")
		testutil.FailErr(t, "close the file", os.Chmod(path, 0))
		if _, err := os.ReadFile(path); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("the closed file can be read: %v", err)
		}
	}
	type trouble struct {
		// links is the error of every move into the recovery folder; copying a closed file fails too.
		links error
		// during is what is wrong while the round ends.
		during func(t *testing.T, w *keptWorker, task *api.WorkerTask, end func())
		// neverMoved says that the workspace has to stay for good.
		neverMoved bool
	}
	for name, tc := range map[string]trouble{
		"a changed file cannot be read": {during: func(t *testing.T, _ *keptWorker, task *api.WorkerTask, end func()) {
			closeFile(t, task)
			end()
		}},
		"the workspace cannot be read after a restart": {during: func(t *testing.T, w *keptWorker, task *api.WorkerTask, end func()) {
			w.start()
			parent := filepath.Dir(task.WorkspaceRoot)
			reopen := func() { testutil.FailErr(t, "open the folder", os.Chmod(parent, 0o700)) }
			testutil.FailErr(t, "close the folder", os.Chmod(parent, 0))
			t.Cleanup(reopen)
			end()
			reopen()
		}},
		"nothing can ever be moved": {links: syscall.EIO, neverMoved: true, during: func(t *testing.T, w *keptWorker, _ *api.WorkerTask, end func()) {
			reopen := w.closeStore()
			end()
			reopen()
		}},
		"no link is possible and the file cannot be read": {links: syscall.EXDEV, during: func(t *testing.T, _ *keptWorker, task *api.WorkerTask, end func()) {
			closeFile(t, task)
			end()
		}},
		"one read of the job fails": {during: func(_ *testing.T, w *keptWorker, _ *api.WorkerTask, end func()) {
			w.failingRead().During("FROM worker_jobs", 1, end)
		}},
	} {
		for _, how := range []string{"finished", "failed", "stopped"} {
			for _, after := range []string{"CB", "B", "XB"} {
				if name != "one read of the job fails" && after == "XB" {
					continue // The next round would only repeat the same trouble.
				}
				t.Run(name+"/"+how+"/"+after, func(t *testing.T) {
					w := newKeptWorker(t, workspaceKind{name: "copied"})
					if tc.links != nil {
						w.faults = func(_ recovery.TransitionPhase, at string) error {
							if at == "link_changed_file" {
								return tc.links
							}
							return nil
						}
						w.start()
					}
					task := w.startRound()
					end := func() error { return endRound(t, w.engine.Queue, task, how) }
					tc.during(t, w, task, func() {
						if err := end(); err != nil {
							t.Logf("first call: %v", err)
						}
					})
					if got, ok := w.engine.Queue.Get(task.ID); !ok || !got.Status.IsTerminal() {
						testutil.FailErr(t, "end the round again", end())
					}
					w.assertEnded(task.ID)
					w.took(task.ID)
					w.assertHeld(how)
					for i := range len(after) {
						w.step(after[i])
						w.assertHeld(how + after[:i+1])
					}
					if _, err := os.Lstat(task.WorkspaceRoot); tc.neverMoved && err != nil {
						t.Fatalf("a workspace whose files are held nowhere else: %v", err)
					}
				})
			}
		}
	}
}

// endRound ends a round as its runner does: a result that cannot be recorded fails the round.
func endRound(t *testing.T, q *worker.SQLQueue, claimed *api.WorkerTask, how string) error {
	t.Helper()
	switch how {
	case "stopped":
		return q.Cancel(t.Context(), claimed.ID, nil)
	case "finished":
		won, err := q.Complete(t.Context(), claimed, api.WorkerResult{Status: "complete", Summary: "done"})
		if err == nil && won {
			return nil
		}
	}
	won, err := q.Fail(t.Context(), claimed, errors.New("provider failed"))
	if err == nil && !won {
		return errors.New("the failure was not recorded")
	}
	return err
}
