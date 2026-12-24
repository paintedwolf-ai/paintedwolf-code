package workerruntime

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/branchretention"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// keptWorker drives one worker's rounds in a copied workspace and remembers every file they wrote.
type keptWorker struct {
	*engineFixture
	actor    workerrecords.Actor
	workerID string
	merge    *worker.MergeService
	steps    int
	// written maps each file a round wrote to its content; result is the job whose checkpoint took it.
	written map[string]string
	result  map[string]string
	results []string
	refused map[string]bool
}

func newKeptWorker(t *testing.T) *keptWorker {
	t.Helper()
	f := newEngineFixture(t)
	f.selector = adapter.NewSelector("", nil, nil, adapter.NewEagerCopyAdapter())
	testdbseed.InsertSession(t, f.database, "coord", testdbseed.DefaultProjectID)
	now := timelayout.Format(time.Now().UTC())
	_, err := f.database.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('child', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'implementer', ?, ?, ?, 'coord', NULL)`, testdbseed.DefaultProjectID, now, now, now)
	testutil.FailErr(t, "insert child", err)
	w := &keptWorker{
		engineFixture: f, actor: workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"},
		written: map[string]string{}, result: map[string]string{}, refused: map[string]bool{},
	}
	w.start()
	created, err := f.engine.Records.CreateWorker(t.Context(), w.actor, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{Name: "fixer", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child"})
	testutil.FailErr(t, "create worker", err)
	w.workerID = created.WorkerID
	return w
}

// start boots an engine over the installation as it is on disk and lets it do its startup work.
func (w *keptWorker) start() {
	w.t.Helper()
	w.boot()
	engine := w.engine
	lanes := &worker.WorkerLanes{
		Lanes: workerlane.New(engine.Workspace, engine.Records), Records: engine.Records,
		State: workerlane.NewM14State(engine.Queue), Checkpoints: engine.Recovery,
	}
	engine.LaneRoots = engine.Records.OpenLaneRoots
	engine.Queue.Branches.SetWorkerLanes(lanes)
	w.merge = &worker.MergeService{
		Queue: engine.Queue, Branches: engine.Queue.Branches, Store: engine.Promotions,
		Workspace: engine.Workspace, DataDir: w.dataRoot, Lanes: lanes,
	}
	testutil.FailErr(w.t, "recover views", engine.RecoverWorkerViews(w.t.Context()))
	if _, err := engine.ReconcileWorkerSandboxes(w.t.Context(), []string{w.project}); err != nil {
		w.t.Logf("reconcile: %v", err)
	}
}

func (w *keptWorker) startRound() *api.WorkerTask {
	w.t.Helper()
	ctx := w.t.Context()
	if w.steps > 0 { // The next round waits until the coordinator has the last one's outcome.
		last := fmt.Sprintf("job-%d", w.steps)
		testutil.FailErr(w.t, "deliver "+last, w.engine.Queue.MarkOutcomeDelivered(ctx, last))
	}
	w.steps++
	id := fmt.Sprintf("job-%d", w.steps)
	_, err := w.engine.Queue.Enqueue(ctx, api.WorkerTask{
		ID: id, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
		WorkspacePath: w.project, WorkspaceRootID: fixtureRootID, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
		AgentType: "implementer", Prompt: "round " + id, Brief: "round " + id,
	})
	testutil.FailErr(w.t, "enqueue "+id, err)
	_, err = w.engine.Records.AdmitRound(ctx, w.actor, workerrecords.Op{ID: "admit-" + id}, w.workerID, workerrecords.RoundSpec{JobID: id, ExecutionTarget: "local"})
	testutil.FailErr(w.t, "admit "+id, err)
	claimed, err := w.engine.Queue.ClaimNext(ctx, worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(w.t, "claim "+id, err)
	task, err := w.engine.Queue.Branches.ClaimWorkerBranch(ctx, claimed.ID)
	testutil.FailErr(w.t, "claim branch "+id, err)
	task.ClaimToken = claimed.ClaimToken
	name := id + ".txt"
	w.written[name] = "written by " + id + "\n"
	writeTreeFile(w.t, task.WorkspaceRoot, name, w.written[name])
	return task
}

// closeStore refuses every write to the checkpoint store, as a volume that went read-only does.
func (f *engineFixture) closeStore() (reopen func()) {
	f.t.Helper()
	root := filepath.Join(enginepaths.WorkerRecoveryRootUnder(f.stateRoot), "checkpoints")
	dirs := []string{filepath.Join(root, "blobs"), filepath.Join(root, "checkpoints")}
	set := func(mode os.FileMode) {
		for _, dir := range dirs {
			testutil.FailErr(f.t, "set mode of the checkpoint store", os.Chmod(dir, mode))
		}
	}
	set(0o500)
	f.t.Cleanup(func() { set(0o700) })
	return func() { set(0o700) }
}

// took notes which result carries what the lane held when the round ended.
func (w *keptWorker) took(job string) {
	w.t.Helper()
	got, ok := w.engine.Queue.Get(job)
	if !ok || got.MergeStatus != api.WorkerMergeStatusPending {
		return
	}
	w.results = append(w.results, job)
	for name := range w.written {
		if w.result[name] == "" {
			w.result[name] = job
		}
	}
}

func (w *keptWorker) step(op byte) {
	w.t.Helper()
	ctx := w.t.Context()
	queue := w.engine.Queue
	switch op {
	case 'W': // A round finishes.
		task := w.startRound()
		won, err := queue.Complete(ctx, task, api.WorkerResult{Status: "complete", Summary: "done"})
		if err != nil || !won {
			w.t.Fatalf("complete %s: won=%v err=%v", task.ID, won, err)
		}
		w.took(task.ID)
	case 'F': // A round fails and its changes are published.
		task := w.startRound()
		won, err := queue.Fail(ctx, task, errors.New("provider failed"))
		if err != nil || !won {
			w.t.Fatalf("fail %s: won=%v err=%v", task.ID, won, err)
		}
		w.took(task.ID)
	case 'X', 'S': // A round fails, or is stopped, while nothing can be published.
		task := w.startRound()
		reopen := w.closeStore()
		var err error
		if op == 'X' {
			_, err = queue.Fail(ctx, task, errors.New("provider failed"))
		} else {
			err = queue.Cancel(ctx, task.ID, nil)
		}
		reopen()
		testutil.FailErr(w.t, "end "+task.ID, err)
	case 'U': // A round fails and leaves a file nothing can read, so nothing can be published either.
		task := w.startRound()
		testutil.FailErr(w.t, "close the file", os.Chmod(filepath.Join(task.WorkspaceRoot, task.ID+".txt"), 0))
		_, err := queue.Fail(ctx, task, errors.New("provider failed"))
		testutil.FailErr(w.t, "end "+task.ID, err)
	case 'L':
		job := w.results[len(w.results)-1]
		out, err := w.merge.PromoteOverlay(ctx, "coord", job, api.PromoteOverlayInput{})
		testutil.FailErr(w.t, "land "+job, err)
		if out.Status != api.WorkerMergeStatusMerged {
			w.t.Fatalf("land %s = %+v", job, out)
		}
	case 'R':
		job := w.results[0]
		out, err := w.merge.RejectOverlay(ctx, "coord", job, "wrong approach")
		testutil.FailErr(w.t, "reject "+job, err)
		for _, id := range append(out.Later, job) {
			w.refused[id] = true
		}
	case 'C':
		_, err := w.engine.Records.Close(ctx, w.actor, workerrecords.Op{ID: "close"}, w.workerID, "done")
		testutil.FailErr(w.t, "close", err)
	case 'B':
		w.start()
	case 'T':
		if _, err := branchretention.ReclaimSealed(ctx, w.engine.BranchRetentionDeps()); err != nil {
			w.t.Fatalf("reclaim: %v", err)
		}
	default:
		w.t.Fatalf("unknown step %q", op)
	}
}

// assertHeld checks that every byte a round wrote is in the project, a checkpoint, a recovery record
// or a workspace. A person who rejected a result gave up what that result carried.
func (w *keptWorker) assertHeld(history string) {
	w.t.Helper()
	recoveryRoot := enginepaths.WorkerRecoveryRootUnder(w.stateRoot)
	places := []string{w.project, filepath.Join(recoveryRoot, "checkpoints", "blobs"), filepath.Join(recoveryRoot, "state", "interrupted"), w.engine.BranchRoot}
	held := map[string]bool{}
	for _, place := range places {
		err := filepath.WalkDir(place, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || !entry.Type().IsRegular() {
				return err
			}
			info, err := entry.Info()
			if err != nil || info.Size() > 1<<10 {
				return err
			}
			if mode := info.Mode().Perm(); mode&0o400 == 0 {
				if err := os.Chmod(path, mode|0o400); err != nil {
					return err
				}
				defer func() { _ = os.Chmod(path, mode) }()
			}
			raw, err := os.ReadFile(path)
			held[string(raw)] = true
			return err
		})
		testutil.FailErr(w.t, "read "+place, err)
	}
	for name, content := range w.written {
		if !held[content] && !w.refused[w.result[name]] {
			w.t.Errorf("after %s: %s is held nowhere", history, name)
		}
	}
}

// Whatever the rounds of a worker do and however its workspace is replaced, landed, rejected, closed
// or reconciled after a restart, nothing a round wrote is removed while no other place holds it.
func TestNothingAWorkerWroteIsRemovedUnheld(t *testing.T) {
	rounds := []string{"W", "F", "X", "S", "WX", "WS", "XW", "WXX", "WXW", "WSX", "U", "WU"}
	settle := []string{"", "L", "R"}
	ends := []string{"W", "XB", "CB", "BT", "TW"}
	for _, r := range rounds {
		for _, s := range settle {
			if s != "" && !strings.ContainsAny(r, "WF") {
				continue
			}
			for _, e := range ends {
				if strings.Contains(r, "U") && strings.Contains(e, "W") {
					continue // A later round cannot publish either.
				}
				history := r + s + e
				t.Run(history, func(t *testing.T) {
					w := newKeptWorker(t)
					for i := range len(history) {
						w.step(history[i])
						w.assertHeld(history[:i+1])
						if t.Failed() {
							return
						}
					}
				})
			}
		}
	}
}

// What a stopped round left is kept apart from its worker's workspace, where the next round goes on.
func TestAKeptCopyDoesNotChangeWithTheWorkspace(t *testing.T) {
	for name, mode := range map[string]os.FileMode{"readable": 0o640, "closed": 0} {
		t.Run(name, func(t *testing.T) {
			w := newKeptWorker(t)
			task := w.startRound()
			live := filepath.Join(task.WorkspaceRoot, task.ID+".txt")
			testutil.FailErr(t, "set mode", os.Chmod(live, mode))
			reopen := w.closeStore()
			err := w.engine.Queue.Cancel(t.Context(), task.ID, nil)
			reopen()
			testutil.FailErr(t, "stop", err)
			records, err := w.engine.Recovery.ListInterruptedRecords(task.ID)
			if err != nil || len(records) != 1 {
				t.Fatalf("records %+v err=%v", records, err)
			}
			info, err := os.Lstat(live)
			testutil.FailErr(t, "the workspace stays", err)
			if info.Mode().Perm() != mode {
				t.Fatalf("keeping a copy changed the file's mode to %v", info.Mode())
			}

			testutil.FailErr(t, "open the live file", os.Chmod(live, 0o600))
			testutil.FailErr(t, "write in place", os.WriteFile(live, []byte("next round\n"), 0o600))
			kept := filepath.Join(records[0].QuarantineDir, "changed", fixtureRootID, task.ID+".txt")
			if records[0].UnknownScope {
				kept = filepath.Join(records[0].QuarantineDir, "tree", task.ID+".txt")
			}
			testutil.FailErr(t, "open the kept file", os.Chmod(kept, 0o600))
			raw, err := os.ReadFile(kept)
			testutil.FailErr(t, "read the kept file", err)
			if string(raw) != w.written[task.ID+".txt"] {
				t.Fatalf("the kept copy now holds %q", raw)
			}
		})
	}
}
