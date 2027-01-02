package workerruntime

import (
	"context"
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
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// workspaceKind is how a history's rounds get their workspace.
type workspaceKind struct {
	name string
	// mounted gives a round a mounted view instead of a copied tree.
	mounted bool
	// ownWorkspace gives each round a workspace of its own, as a job without a recorded round has.
	ownWorkspace bool
}

func (k workspaceKind) selector() *adapter.Selector {
	if k.mounted {
		return mountedSelector()
	}
	return materializedSelector()
}

// keptWorker drives one worker's rounds and remembers every file they wrote.
type keptWorker struct {
	*engineFixture
	kind     workspaceKind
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

func newKeptWorker(t *testing.T, kind workspaceKind) *keptWorker {
	t.Helper()
	f := newEngineFixture(t)
	testdbseed.InsertSession(t, f.database, "coord", testdbseed.DefaultProjectID)
	now := timelayout.Format(time.Now().UTC())
	_, err := f.database.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('child', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'implementer', ?, ?, ?, 'coord', NULL)`, testdbseed.DefaultProjectID, now, now, now)
	testutil.FailErr(t, "insert child", err)
	w := &keptWorker{
		engineFixture: f, kind: kind, actor: workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"},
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
	w.selector = w.kind.selector()
	w.boot()
	engine := w.engine
	w.useLanes()
	testutil.FailErr(w.t, "recover views", engine.RecoverWorkerViews(w.t.Context()))
	if _, err := engine.ReconcileWorkerSandboxes(w.t.Context(), []string{w.project}); err != nil {
		w.t.Logf("reconcile: %v", err)
	}
}

// useLanes gives the engine's queue the worker's lanes, and each result its round's checkpoint, as the
// product does.
func (w *keptWorker) useLanes() {
	engine := w.engine
	lanes := &worker.WorkerLanes{
		Lanes: workerlane.New(engine.Workspace, engine.Records), Records: engine.Records,
		State: workerlane.NewM14State(engine.Tasks), Checkpoints: engine.Recovery,
	}
	engine.Queue.Branches.SetWorkerLanes(lanes)
	w.t.Cleanup(session.SetRoundCheckpoints(engine.Records.RoundByJob))
	w.merge = &worker.MergeService{
		Queue: engine.Tasks, Branches: engine.Queue.Branches, Store: engine.Promotions,
		Workspace: engine.Workspace, DataDir: w.dataRoot, Lanes: lanes,
	}
}

// startRound gives the next round its workspace and lets it work there. It returns nil for a round that
// was refused because its workspace is gone; that round wrote nothing.
func (w *keptWorker) startRound() *api.WorkerTask {
	w.t.Helper()
	ctx := w.t.Context()
	if w.steps > 0 && !w.kind.ownWorkspace { // The next round waits until the coordinator has the last one's outcome.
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
	if !w.kind.ownWorkspace {
		_, err = w.engine.Records.AdmitRound(ctx, w.actor, workerrecords.Op{ID: "admit-" + id}, w.workerID, workerrecords.RoundSpec{JobID: id, ExecutionTarget: "local"})
		testutil.FailErr(w.t, "admit "+id, err)
	}
	claimed, err := w.engine.Queue.ClaimNext(ctx, worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(w.t, "claim "+id, err)
	task, err := w.engine.Queue.Branches.ClaimWorkerBranch(ctx, claimed.ID)
	if errors.Is(err, worker.ErrWorkerBranchGone) {
		_, err = w.engine.Queue.Fail(ctx, claimed, err)
		testutil.FailErr(w.t, "fail the refused "+id, err)
		return nil
	}
	testutil.FailErr(w.t, "claim branch "+id, err)
	task.ClaimToken = claimed.ClaimToken
	w.work(task)
	return task
}

// work adds a file, changes the one every round changes, and removes the last round's temporary file.
func (w *keptWorker) work(task *api.WorkerTask) {
	w.t.Helper()
	w.write(task, task.ID+".txt", "written by "+task.ID+"\n")
	w.write(task, "shared.txt", "changed by "+task.ID+"\n")
	for name := range w.written {
		if strings.HasSuffix(name, ".tmp") {
			w.remove(task, name)
		}
	}
	w.write(task, task.ID+".tmp", "temporary for "+task.ID+"\n")
}

// view is the mounted view that serves the round's workspace, or nil if it is a plain folder.
func (w *keptWorker) view(task *api.WorkerTask) *adapter.PreparedView {
	state, ok := workspace.BranchWorkspaceState(task.WorkspaceRoot)
	if !ok || !w.kind.mounted {
		return nil
	}
	view, _ := adaptertest.LiveView(w.bound, state.Identity.ViewID)
	return view
}

func (w *keptWorker) write(task *api.WorkerTask, name, content string) {
	w.t.Helper()
	w.written[name] = content
	delete(w.result, name)
	if view := w.view(task); view != nil {
		_, err := view.Core.WriteFile(layeredfs.QualifiedPath{RootID: fixtureRootID, Rel: name}, []byte(content), 0o644)
		testutil.FailErr(w.t, "write "+name+" through the view", err)
		return
	}
	writeTreeFile(w.t, task.WorkspaceRoot, name, content)
}

// remove deletes a file of an earlier round if this round's workspace has it.
func (w *keptWorker) remove(task *api.WorkerTask, name string) {
	w.t.Helper()
	var err error
	if view := w.view(task); view != nil {
		err = view.Core.Unlink(layeredfs.QualifiedPath{RootID: fixtureRootID, Rel: name}, false)
	} else {
		err = os.Remove(filepath.Join(task.WorkspaceRoot, name))
	}
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	testutil.FailErr(w.t, "remove "+name, err)
	delete(w.written, name)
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
	got, ok := w.engine.Tasks.Get(job)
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
		if task == nil {
			return
		}
		won, err := queue.Complete(ctx, task, api.WorkerResult{Status: "complete", Summary: "done"})
		if err != nil && w.kind.mounted && w.view(task) == nil {
			// The executor fails a round whose changes could not be published.
			won, err = queue.Fail(ctx, task, err)
		}
		if err != nil || !won {
			w.t.Fatalf("complete %s: won=%v err=%v", task.ID, won, err)
		}
		w.took(task.ID)
	case 'F': // A round fails and its changes are published.
		task := w.startRound()
		if task == nil {
			return
		}
		won, err := queue.Fail(ctx, task, errors.New("provider failed"))
		if err != nil || !won {
			w.t.Fatalf("fail %s: won=%v err=%v", task.ID, won, err)
		}
		w.took(task.ID)
	case 'X', 'S': // A round fails, or is stopped, while nothing can be published.
		task := w.startRound()
		if task == nil {
			return
		}
		reopen := w.closeStore()
		var err error
		if op == 'X' {
			_, err = queue.Fail(ctx, task, errors.New("provider failed"))
		} else {
			err = queue.Cancel(ctx, task.ID, nil)
		}
		reopen()
		testutil.FailErr(w.t, "end "+task.ID, err)
		w.assertEnded(task.ID)
	case 'P': // A round's changes are published, and it is stopped before its result is recorded.
		task := w.startRound()
		if task == nil {
			return
		}
		_, err := workspace.PublishBranchCheckpoint(ctx, w.stateRoot, task.WorkspaceRoot)
		if err != nil && (!w.kind.mounted || w.view(task) != nil) {
			testutil.FailErr(w.t, "publish "+task.ID, err)
		}
		testutil.FailErr(w.t, "stop "+task.ID, queue.Cancel(ctx, task.ID, nil))
		w.assertEnded(task.ID)
	case 'U': // A round fails and leaves a file that its owner may not read.
		task := w.startRound()
		testutil.FailErr(w.t, "close the file", os.Chmod(filepath.Join(task.WorkspaceRoot, task.ID+".txt"), 0))
		_, err := queue.Fail(ctx, task, errors.New("provider failed"))
		testutil.FailErr(w.t, "end "+task.ID, err)
		w.assertEnded(task.ID)
	case 'L':
		if !w.delivered() {
			return
		}
		job := w.results[len(w.results)-1]
		out, err := w.merge.PromoteOverlay(ctx, "coord", job, api.PromoteOverlayInput{})
		testutil.FailErr(w.t, "land "+job, err)
		if out.Status != api.WorkerMergeStatusMerged {
			w.t.Fatalf("land %s = %+v", job, out)
		}
	case 'R':
		if !w.delivered() {
			return
		}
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

// delivered reports that a round has a result to decide on. Only a mounted workspace that lost its view
// before it ever published leaves its rounds without one.
func (w *keptWorker) delivered() bool {
	w.t.Helper()
	if len(w.results) == 0 && !w.kind.mounted {
		w.t.Fatal("no round delivered a result")
	}
	return len(w.results) > 0
}

func (w *keptWorker) assertEnded(job string) {
	w.t.Helper()
	if got, ok := w.engine.Tasks.Get(job); !ok || !got.Status.IsTerminal() {
		w.t.Fatalf("round %s did not end: %+v", job, got)
	}
}

// assertHeld checks that the latest bytes of every file a round wrote are in the project, a checkpoint, a
// recovery record or a workspace. It collects first, as the next start does, so a checkpoint counts only
// while something names it. A person who rejected a result gave up what that result carried.
func (w *keptWorker) assertHeld(history string) {
	w.t.Helper()
	_, err := w.engine.Recovery.CollectGarbage(w.t.Context())
	testutil.FailErr(w.t, "collect", err)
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
	settle := []string{"", "L", "R"}
	for _, c := range []struct {
		kind         workspaceKind
		rounds, ends []string
	}{
		{
			kind:   workspaceKind{name: "copied"},
			rounds: []string{"W", "F", "X", "S", "P", "WX", "WS", "WP", "XW", "SW", "WXX", "WXW", "WSX", "U", "WU"},
			ends:   []string{"W", "XB", "CB", "BT", "TW"},
		},
		{
			kind:   workspaceKind{name: "mounted", mounted: true},
			rounds: []string{"W", "F", "X", "S", "P", "WX", "WS", "XW", "SW", "SX", "WSW", "WPW"},
			ends:   []string{"W", "CB", "BT", "BW", "SCB"},
		},
		{
			kind:   workspaceKind{name: "copied, one per job", ownWorkspace: true},
			rounds: []string{"W", "F", "X", "S", "P", "WS", "WP"},
			ends:   []string{"B", "TB"},
		},
		{
			kind:   workspaceKind{name: "mounted, one per job", mounted: true, ownWorkspace: true},
			rounds: []string{"W", "F", "X", "S", "P", "WS", "WP"},
			ends:   []string{"B", "TB"},
		},
	} {
		for _, r := range c.rounds {
			for _, s := range settle {
				if s != "" && !strings.ContainsAny(r, "WF") {
					continue
				}
				for _, e := range c.ends {
					history := r + s + e
					t.Run(c.kind.name+"/"+history, func(t *testing.T) {
						w := newKeptWorker(t, c.kind)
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
}

// filesUnder lists what is on disk under each root. Content written in place shows in the time, a replaced
// file in its identity.
func filesUnder(t *testing.T, roots ...string) map[string]fs.FileInfo {
	t.Helper()
	found := map[string]fs.FileInfo{}
	for _, root := range roots {
		testutil.FailErr(t, "list "+root, filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			found[path], err = entry.Info()
			return err
		}))
	}
	return found
}

func assertSameFiles(t *testing.T, after string, want, got map[string]fs.FileInfo) {
	t.Helper()
	for path, info := range want {
		now, ok := got[path]
		if !ok || !os.SameFile(info, now) || info.Mode() != now.Mode() || info.Size() != now.Size() || !info.ModTime().Equal(now.ModTime()) {
			t.Errorf("%s changed %s", after, path)
		}
		delete(got, path)
	}
	for path := range got {
		t.Errorf("%s added %s", after, path)
	}
}

// A result is reviewed and landed while the worker's next round works in the same workspace. The preview
// writes nothing, and landing leaves the round's files as they are.
func TestAResultIsDecidedWhileTheNextRoundWorks(t *testing.T) {
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	for _, kind := range []workspaceKind{{name: "copied"}, {name: "mounted", mounted: true}} {
		for _, first := range []byte{'W', 'F'} {
			for _, end := range []string{"complete", "stop"} {
				history := fmt.Sprintf("%s/%c, then %s", kind.name, first, end)
				t.Run(history, func(t *testing.T) {
					w := newKeptWorker(t, kind)
					w.step(first)
					next := w.startRound()
					places := []string{w.project, w.engine.BranchRoot, enginepaths.WorkerRecoveryRootUnder(w.stateRoot)}
					before := filesUnder(t, places...)
					_, err := w.merge.PreviewForSession(t.Context(), "coord", w.results[0], "", nil)
					testutil.FailErr(t, "preview", err)
					assertSameFiles(t, "the preview", before, filesUnder(t, places...))

					working := filesUnder(t, next.WorkspaceRoot)
					w.step('L')
					assertSameFiles(t, "landing", working, filesUnder(t, next.WorkspaceRoot))
					w.assertHeld("landing")

					if end == "complete" {
						won, err := w.engine.Queue.Complete(t.Context(), next, api.WorkerResult{Status: "complete", Summary: "done"})
						if err != nil || !won {
							t.Fatalf("complete: won=%v err=%v", won, err)
						}
						w.took(next.ID)
						w.step('L')
					} else {
						reopen := w.closeStore()
						err := w.engine.Queue.Cancel(t.Context(), next.ID, nil)
						reopen()
						testutil.FailErr(t, "stop", err)
						w.assertEnded(next.ID)
					}
					w.step('B')
					w.assertHeld(history)
				})
			}
		}
	}
}

// contestedWorkspaces lets others ask for a workspace that is about to go: before its removal has it, and
// while the removal has it.
type contestedWorkspaces struct {
	*workspace.Manager
	before, during func(root string) error
}

func (c *contestedWorkspaces) DestroyWorkerWorkspace(ctx context.Context, binding *workspace.Binding) error {
	contested := *binding
	contested.ReleaseReference = func(held workspace.HeldFolder, proof *recovery.WorkingProof) (bool, error) {
		if err := c.during(binding.Root); err != nil {
			return false, err
		}
		return binding.ReleaseReference(held, proof)
	}
	if err := c.before(binding.Root); err != nil {
		return err
	}
	return c.Manager.DestroyWorkerWorkspace(ctx, &contested)
}

// Landing or rejecting a result and evicting its workspace start from opposite ends. The first has given
// its read of the workspace back when the removal begins, and the second gives up while the removal lasts.
func TestLandingAndEvictionDoNotWaitForEachOther(t *testing.T) {
	for _, kind := range []workspaceKind{
		{name: "copied, one per job", ownWorkspace: true},
		{name: "mounted, one per job", mounted: true, ownWorkspace: true},
	} {
		for _, decide := range []byte{'L', 'R'} {
			t.Run(kind.name+"/"+string(decide), func(t *testing.T) {
				w := newKeptWorker(t, kind)
				w.step('W')
				contested := 0
				w.merge.Workspace = &contestedWorkspaces{Manager: w.engine.Workspace,
					before: func(root string) error {
						contested++
						release, err := workspace.HoldBranchAddress(t.Context(), w.stateRoot, root)
						if err == nil {
							release()
						}
						return err
					},
					during: func(root string) error {
						contested++
						if err := workspace.EvictJobTree(t.Context(), w.stateRoot, root, nil); !errors.Is(err, workspace.ErrBranchInUse) {
							t.Errorf("evict a workspace that is being removed: %v", err)
						}
						return nil
					},
				}
				task, _ := w.engine.Tasks.Get(w.results[0])
				w.step(decide)
				_, statErr := os.Lstat(task.WorkspaceRoot)
				if contested != 2 {
					t.Fatalf("asked %d times, want 2 (workspace err: %v)", contested, statErr)
				}
				if kind.mounted {
					if !errors.Is(statErr, fs.ErrNotExist) {
						t.Fatalf("mounted workspace remained after %c: %v", decide, statErr)
					}
				} else if statErr != nil {
					t.Fatalf("published copy vanished after %c: %v", decide, statErr)
				}
			})
		}
	}
}
