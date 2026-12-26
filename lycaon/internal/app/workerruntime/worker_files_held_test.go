package workerruntime

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/branchretention"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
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
	// full is a volume with no room for a copy in the recovery folder.
	full bool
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
	f.faults = func(_ recovery.TransitionPhase, at string) error {
		if w.full && at == "copy_changed_file" {
			return syscall.ENOSPC
		}
		return nil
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
	engine.LaneRoots = engine.Records.OpenLaneRoots
	w.useLanes()
	testutil.FailErr(w.t, "recover views", engine.RecoverWorkerViews(w.t.Context()))
	if _, err := engine.ReconcileWorkerSandboxes(w.t.Context(), []string{w.project}); err != nil {
		w.t.Logf("reconcile: %v", err)
	}
}

// useLanes gives the engine's queue the worker's lanes, as the product does.
func (w *keptWorker) useLanes() {
	engine := w.engine
	lanes := &worker.WorkerLanes{
		Lanes: workerlane.New(engine.Workspace, engine.Records), Records: engine.Records,
		State: workerlane.NewM14State(engine.Queue), Checkpoints: engine.Recovery,
	}
	engine.Queue.Branches.SetWorkerLanes(lanes)
	w.merge = &worker.MergeService{
		Queue: engine.Queue, Branches: engine.Queue.Branches, Store: engine.Promotions,
		Workspace: engine.Workspace, DataDir: w.dataRoot, Lanes: lanes,
	}
}

// startRound gives the next round its workspace and lets it work there. It returns nil for a round that
// was refused, because its workspace is gone or because it holds files that cannot be saved; that round
// wrote nothing. However the last round ended, a
// round that is not refused can deliver, for which a mounted workspace needs its view.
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
	var unsaved *recovery.RuntimeBlockedError
	if errors.Is(err, worker.ErrWorkerBranchGone) || errors.As(err, &unsaved) {
		if code := worker.ExecuteFailureCode(err); w.full && unsaved != nil && code != string(api.ApiErrorCodeWorkerWorkspaceDiskFull) {
			w.t.Fatalf("a round refused for lack of room fails as %s: %v", code, err)
		}
		_, err = w.engine.Queue.Fail(ctx, claimed, err)
		testutil.FailErr(w.t, "fail the refused "+id, err)
		return nil
	}
	testutil.FailErr(w.t, "claim branch "+id, err)
	task.ClaimLease.ClaimToken = claimed.ClaimLease.ClaimToken
	if w.kind.mounted && w.view(task) == nil {
		w.t.Fatalf("%s got a mounted workspace without its view", id)
	}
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
	state, _, ok := workspace.BranchWorkspaceState(task.WorkspaceRoot)
	if !ok || !w.kind.mounted {
		return nil
	}
	_, view, _ := w.views.AdapterForView(state.Identity.ViewID)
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
func (w *keptWorker) closeStore() (reopen func()) {
	w.t.Helper()
	root := filepath.Join(enginepaths.WorkerRecoveryRootUnder(w.stateRoot), "checkpoints")
	return w.closeDirs(filepath.Join(root, "blobs"), filepath.Join(root, "checkpoints"))
}

// closeDirs refuses every write to the folders until it is undone.
func (w *keptWorker) closeDirs(dirs ...string) (reopen func()) {
	w.t.Helper()
	set := func(mode os.FileMode) {
		for _, dir := range dirs {
			testutil.FailErr(w.t, "set mode of "+dir, os.Chmod(dir, mode))
		}
	}
	set(0o500)
	w.t.Cleanup(func() { set(0o700) })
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
		if task == nil {
			return
		}
		won, err := queue.Complete(ctx, task, api.WorkerResult{Status: "complete", Summary: "done"})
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
	case 'D': // The engine ends during a round, which is stopped after the next start; no file can be saved then.
		task := w.startRound()
		if task == nil {
			return
		}
		reopen := w.closeDirs(filepath.Join(w.engine.Recovery.RootDir(), "interrupted"))
		w.start()
		err := w.engine.Queue.Cancel(ctx, task.ID, nil)
		reopen()
		testutil.FailErr(w.t, "stop "+task.ID, err)
		w.assertEnded(task.ID)
	case 'E': // As D, on a full volume and for a round that had published its changes and gone on.
		task := w.startRound()
		if task == nil {
			return
		}
		_, err := workspace.PublishRoundCheckpoint(ctx, task.WorkspaceRoot, "")
		testutil.FailErr(w.t, "publish "+task.ID, err)
		w.write(task, "shared.txt", "changed again by "+task.ID+"\n")
		w.write(task, task.ID+".late", "written late by "+task.ID+"\n")
		w.full = true
		w.start()
		err = w.engine.Queue.Cancel(ctx, task.ID, nil)
		w.full = false
		testutil.FailErr(w.t, "stop "+task.ID, err)
		w.assertEnded(task.ID)
	case 'N': // After E, a round is asked for while the volume is still full. A later one saves the files.
		w.full = true
		task := w.startRound()
		w.full = false
		if task != nil {
			w.t.Fatalf("%s started over files that could not be saved", task.ID)
		}
	case 'M': // The record of the last round's workspace is lost, and a file there is in no checkpoint.
		task, _ := queue.Get(fmt.Sprintf("job-%d", w.steps))
		w.write(task, "beside.txt", "in no checkpoint\n")
		testutil.FailErr(w.t, "lose the workspace's record", os.RemoveAll(enginepaths.MetaDirForBranchRoot(task.WorkspaceRoot)))
	case 'P': // A round's changes are published, and it is stopped before its result is recorded.
		task := w.startRound()
		if task == nil {
			return
		}
		_, err := workspace.PublishRoundCheckpoint(ctx, task.WorkspaceRoot, "")
		testutil.FailErr(w.t, "publish "+task.ID, err)
		testutil.FailErr(w.t, "stop "+task.ID, queue.Cancel(ctx, task.ID, nil))
		w.assertEnded(task.ID)
	case 'U': // A round fails and leaves a file nothing can read, so nothing can be published either.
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
		want := w.reclaimable()
		if report, err := branchretention.ReclaimSealed(ctx, w.engine.BranchRetentionDeps()); err != nil || report.EvictedIdle+report.EvictedBudget != want {
			w.t.Fatalf("reclaimed %+v, want %d: %v", report, want, err)
		}
	default:
		w.t.Fatalf("unknown step %q", op)
	}
}

// reclaimable counts the workspaces that wait only for a decision on their result. Retention finds a
// workspace by its job, so it leaves the one a worker keeps, and it leaves one with a live view.
func (w *keptWorker) reclaimable() int {
	w.t.Helper()
	count := 0
	for step := range w.steps {
		task, ok := w.engine.Queue.Get(fmt.Sprintf("job-%d", step+1))
		if !ok || !w.kind.ownWorkspace || w.kind.mounted || task.MergeStatus != api.WorkerMergeStatusPending {
			continue
		}
		if _, err := os.Lstat(task.WorkspaceRoot); err == nil {
			count++
		}
	}
	return count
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
	if got, ok := w.engine.Queue.Get(job); !ok || !got.Status.IsTerminal() {
		w.t.Fatalf("round %s did not end: %+v", job, got)
	}
}

// assertHeld checks that the latest bytes of every file a round wrote are in the project, a checkpoint, a
// recovery record or a workspace. It collects first, as the next start does. A checkpoint counts only
// while something names it, and a saved copy only once its record is written: nobody finds it without. A
// person who rejected a result gave up what that result carried.
func (w *keptWorker) assertHeld(history string) {
	w.t.Helper()
	_, err := w.engine.Recovery.CollectGarbage(w.t.Context())
	testutil.FailErr(w.t, "collect", err)
	places := []string{w.project, filepath.Join(enginepaths.WorkerRecoveryRootUnder(w.stateRoot), "checkpoints", "blobs"), w.engine.BranchRoot}
	records, err := w.engine.Recovery.ListInterruptedRecords("")
	testutil.FailErr(w.t, "list recovery records", err)
	for _, record := range records {
		places = append(places, record.QuarantineDir)
	}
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
			rounds: []string{"W", "F", "X", "S", "P", "WX", "WS", "WP", "XW", "SW", "WXX", "WXW", "WSX", "U", "WU", "D", "WDW"},
			ends:   []string{"W", "XB", "CB", "BT", "TW"},
		},
		{
			kind:   workspaceKind{name: "mounted", mounted: true},
			rounds: []string{"W", "F", "X", "S", "P", "WX", "WS", "XW", "SW", "SX", "WSW", "WPW", "D", "WD", "WDW", "E", "EN", "EW", "WE"},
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
		{
			kind:   workspaceKind{name: "copied, one per job, its record lost", ownWorkspace: true},
			rounds: []string{"WM"},
			ends:   []string{"B"},
		},
	} {
		for _, r := range c.rounds {
			for _, s := range settle {
				last := strings.LastIndexAny(r, "WF")
				if s != "" && last < 0 {
					continue
				}
				if s == "L" && strings.ContainsAny(r[last+1:], "XSUDE") {
					continue // Landing writes the landed files back over what a later round could not publish.
				}
				if s == "L" && strings.Contains(r, "M") {
					continue // Landing compares with the base, which went with the record.
				}
				for _, e := range c.ends {
					if strings.Contains(r, "U") && strings.Contains(e, "W") {
						continue // A later round cannot publish either.
					}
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

// Deciding on a result, or stopping a round, does not wait for whoever reads its workspace. The next
// reconciliation after the read removes it.
func TestNoDecisionWaitsForAReader(t *testing.T) {
	w := newKeptWorker(t, workspaceKind{name: "copied, one per job", ownWorkspace: true})
	read := func(task *api.WorkerTask) (root string, stop func()) {
		stop, err := workspace.AcquireBranchUse(t.Context(), task.WorkspaceRoot)
		testutil.FailErr(t, "read "+task.ID, err)
		return task.WorkspaceRoot, stop
	}
	var roots []string
	var stops []func()
	for range 2 {
		w.step('W')
		task, _ := w.engine.Queue.Get(w.results[len(w.results)-1])
		root, stop := read(task)
		roots, stops = append(roots, root), append(stops, stop)
	}
	w.step('L')
	w.step('R')
	task := w.startRound()
	root, stop := read(task)
	roots, stops = append(roots, root), append(stops, stop)
	testutil.FailErr(t, "stop "+task.ID, w.engine.Queue.Cancel(t.Context(), task.ID, nil))
	w.assertEnded(task.ID)
	for i, root := range roots {
		_, err := os.Lstat(root)
		testutil.FailErr(t, "find a workspace that is read", err)
		stops[i]()
	}
	w.start()
	w.assertHeld("the reads ended")
	for _, root := range roots {
		if _, err := os.Lstat(root); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("a decided workspace stays after its read ended: %v", err)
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
	contested.Removal = func(ctx context.Context) (workspace.RemovalGrounds, error) {
		if err := c.during(binding.Root); err != nil {
			return workspace.RemovalGrounds{}, err
		}
		return binding.Removal(ctx)
	}
	if err := c.before(binding.Root); err != nil {
		return err
	}
	return c.Manager.DestroyWorkerWorkspace(ctx, &contested)
}

// Landing or rejecting a result and evicting its workspace start from opposite ends. The first has given
// its read of the workspace back when the removal begins, and the second gives up while the removal lasts.
func TestLandingAndEvictionDoNotWaitForEachOther(t *testing.T) {
	for _, decide := range []byte{'L', 'R'} {
		t.Run(string(decide), func(t *testing.T) {
			w := newKeptWorker(t, workspaceKind{name: "copied, one per job", ownWorkspace: true})
			w.step('W')
			contested := 0
			w.merge.Workspace = &contestedWorkspaces{Manager: w.engine.Workspace,
				before: func(root string) error {
					contested++
					hold, err := workspace.HoldBranch(root)
					hold.Release()
					return err
				},
				during: func(root string) error {
					contested++
					if err := w.engine.Workspace.EvictWorkerBranch(t.Context(), root); !errors.Is(err, workspace.ErrBranchInUse) {
						t.Errorf("evict a workspace that is being removed: %v", err)
					}
					return nil
				},
			}
			task, _ := w.engine.Queue.Get(w.results[0])
			w.step(decide)
			if _, err := os.Lstat(task.WorkspaceRoot); contested != 2 || !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("asked %d times, and the workspace: %v", contested, err)
			}
		})
	}
}
