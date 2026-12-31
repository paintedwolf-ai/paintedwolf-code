//go:build darwin || linux

package workerruntime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testvolume"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
)

type checkedFolder string

func (r checkedFolder) ValidateMeta(context.Context) error {
	_, err := workspace.LoadBranchLayout(string(r))
	return err
}

func (r checkedFolder) EnsureParents(_ context.Context, rel string) error {
	return workspace.EnsureParents(string(r), rel)
}

func TestToolAndLeaseCheckTheRegisteredFolder(t *testing.T) {
	volume, ran := testvolume.New(t, testvolume.Movable)
	if ran {
		return
	}
	ctx := t.Context()
	f := restartFixture(t, volume.Dir(t, "worker"))
	task := f.claimDefaultWorker()
	root := task.WorkspaceRoot
	folder := enginepaths.WorkerPlacementFolderOf(root)
	if folder == "" {
		t.Fatal("worker is not on the second disk")
	}
	other := restartFixture(t, volume.Dir(t, "peer"))
	peer := other.claimDefaultWorker()
	marker := filepath.Join(folder, "placement.json")
	foreign, err := os.ReadFile(filepath.Join(enginepaths.WorkerPlacementFolderOf(peer.WorkspaceRoot), "placement.json"))
	testutil.FailErr(t, "read peer marker", err)
	own, err := os.ReadFile(marker)
	testutil.FailErr(t, "read worker marker", err)
	service := workerworkspace.New(nil, nil, func(path string) (tools.BranchWorkspace, error) {
		return checkedFolder(path), nil
	})
	defer service.Close()
	service.SetTasks(f.engine.Tasks)
	service.SetBranches(f.engine.Queue.Branches)
	fresh := tools.ToolContext{Identity: tools.InvocationIdentity{WorkerJobID: task.ID}}
	bound, err := service.EnsureBranch(ctx, fresh)
	testutil.FailErr(t, "initial binding", err)
	check := func(name string, present bool) {
		t.Helper()
		for _, input := range []tools.ToolContext{fresh, bound} {
			out, err := service.EnsureBranch(ctx, input)
			if present && (err != nil || out.Source.WorkerBranchRoot != root || out.Source.BranchWorkspace == nil) ||
				!present && !errors.Is(err, workspace.ErrBranchVolumeUnavailable) {
				t.Errorf("%s bound=%v: root=%q err=%v", name, input.Source.WorkerBranchRoot != "", out.Source.WorkerBranchRoot, err)
			}
		}
		_, lease, _, err := f.engine.Queue.Branches.EnsureWorkerBranch(ctx, task.ID)
		if lease != nil {
			lease.Release()
		}
		if present && (err != nil || lease == nil) || !present && (lease != nil || !errors.Is(err, workspace.ErrBranchVolumeUnavailable)) {
			t.Errorf("%s lease=%v err=%v", name, lease, err)
		}
	}
	check("there", true)
	fseffect.ReleaseCachedParents(volume.Root)
	volume.Eject(t)
	check("away", false)
	volume.Remount(t)
	check("back", true)
	testutil.FailErr(t, "foreign marker", os.WriteFile(marker, foreign, 0o600))
	check("foreign", false)
	testutil.FailErr(t, "remove marker", os.Remove(marker))
	check("absent marker", false)
	testutil.FailErr(t, "restore marker", os.WriteFile(marker, own, 0o600))
	check("restored", true)
	assertBranchBytes(t, peer.WorkspaceRoot, "trunk\n")
}

func TestFailedPublicationKeepsPlacedProof(t *testing.T) {
	volume, ran := testvolume.New(t, testvolume.Movable)
	if ran {
		return
	}
	ctx := t.Context()
	f := restartFixture(t, volume.Dir(t, "project"))
	task := f.claimJob()
	prep := workerlane.Preparation{
		ViewID: task.ID, ProjectID: testdbseed.DefaultProjectID, ActiveRootID: fixtureRootID,
		Roots: []projectroot.RootRef{{ID: fixtureRootID, Label: "project", Path: f.project, IsPrimary: true}},
	}
	failed := errors.New("publication refused")
	var root string
	err := prep.Publish(ctx, f.engine.Workspace, f.engine.Workspace.DestroyWorkerWorkspace, func(b *workspace.Binding, _ workspace.SandboxLayout, _ *workspacebaseline.SourceSnapshot) error {
		root = b.Root
		return failed
	})
	if !errors.Is(err, failed) || errors.Is(err, workspace.ErrBranchVolumeUnavailable) || enginepaths.WorkerPlacementFolderOf(root) == "" {
		t.Fatalf("publication at %q: %v", root, err)
	}
	meta, err := workspace.ReadBranchMeta(f.stateRoot, root)
	testutil.FailErr(t, "read proof", err)
	if meta.Release == nil {
		t.Fatal("failed publication left no release proof")
	}
	assertBranchBytes(t, root, "trunk\n")
	testutil.FailErr(t, "edit project", os.WriteFile(filepath.Join(f.project, "app.txt"), []byte("next"), 0o644))
	claimed, err := f.boot().Queue.Branches.ClaimWorkerBranch(ctx, task.ID)
	testutil.FailErr(t, "claim after publication failure", err)
	assertBranchBytes(t, claimed.WorkspaceRoot, "next")
}

type waitingForFolder struct {
	context.Context
	once    sync.Once
	waiting chan struct{}
}

func (w *waitingForFolder) Done() <-chan struct{} {
	w.once.Do(func() { close(w.waiting) })
	return w.Context.Done()
}

func checkIndependentSettlement(t *testing.T, f *engineFixture, id, root, peer string) {
	t.Helper()
	ctx := t.Context()
	started, finish := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(finish) })
	defer release()
	f.script.onSettle = holdSettlement(started, finish)
	lease := func(ctx context.Context, job string) error {
		_, held, _, err := f.engine.Queue.Branches.EnsureWorkerBranch(ctx, job)
		if held != nil {
			held.Release()
		}
		return err
	}
	first := make(chan error, 1)
	caller, stop := context.WithCancel(ctx)
	defer stop()
	go func() { first <- lease(caller, id) }()
	select {
	case <-started:
	case err := <-first:
		t.Fatalf("lease returned before settlement: %v", err)
	}
	second := make(chan error, 1)
	wait := &waitingForFolder{Context: ctx, waiting: make(chan struct{})}
	go func() { second <- f.engine.Workspace.CheckFolder(wait, root) }()
	select {
	case <-wait.waiting:
	case err := <-second:
		t.Fatalf("second use bypassed settlement: %v", err)
	}
	stop()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("stopped caller: %v", err)
	}
	testutil.FailErr(t, "lease unrelated worker", lease(ctx, peer))
	service := workerworkspace.New(nil, nil, func(path string) (tools.BranchWorkspace, error) {
		return checkedFolder(path), nil
	})
	defer service.Close()
	service.SetTasks(f.engine.Tasks)
	service.SetBranches(f.engine.Queue.Branches)
	call, err := service.EnsureBranch(ctx, tools.ToolContext{Identity: tools.InvocationIdentity{WorkerJobID: peer}})
	testutil.FailErr(t, "bind unrelated worker", err)
	testutil.FailErr(t, "use unrelated worker", tools.ValidateWorkerBranch(ctx, call))
	release()
	testutil.FailErr(t, "returning lease", lease(ctx, id))
	testutil.FailErr(t, "second use", <-second)
}

func TestSharedConnectionDuringDiscoveryAndUse(t *testing.T) {
	for _, restart := range []bool{true, false} {
		t.Run(map[bool]string{true: "discovery", false: "use"}[restart], func(t *testing.T) {
			ctx := t.Context()
			f := newEngineFixture(t)
			m := f.engine.Workspace
			a, b := interruptedCopy(t, f, "first"), interruptedCopy(t, f, "second")
			for _, dir := range []string{a, b} {
				testutil.FailErr(t, "create folder", os.MkdirAll(dir, 0o750))
			}
			serving := filepath.Join(f.engine.BranchRoot, ".adapter", "project", "earlier")
			if restart {
				testutil.FailErr(t, "prepare registration", os.MkdirAll(filepath.Dir(serving), 0o750))
				testutil.FailErr(t, "block inventory", os.Symlink(a, serving))
				if _, err := m.RecoverWorkerViews(ctx); err == nil {
					t.Fatal("discovery followed a linked directory")
				}
				testutil.FailErr(t, "restore inventory", os.Remove(serving))
			}
			testutil.FailErr(t, "record common parent", adapter.WriteRecordedConnection(serving, adapter.RecordedConnection{
				AdapterID: adapter.AdapterFUSELinux, ViewID: "earlier", RootID: fixtureRootID,
				MountPath: filepath.Dir(a), FSName: "earlier", DevMajorMinor: "0:999",
				Server: adapter.ProcessIdentity{PID: 1 << 30, Started: 1},
			}))
			if !restart {
				f.script.set(adapter.ConnectionServerAlive)
				_, err := m.RecoverWorkerViews(ctx)
				testutil.FailErr(t, "inventory", err)
			}
			before := len(f.script.calls())
			started, finish := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(finish) })
			defer release()
			f.script.set(adapter.ConnectionDetached)
			f.script.onSettle = holdSettlement(started, finish)
			first, second := make(chan error, 1), make(chan error, 1)
			go func() { first <- m.CheckFolder(ctx, a) }()
			select {
			case <-started:
			case err := <-first:
				t.Fatalf("first skipped settlement: %v", err)
			}
			wait := &waitingForFolder{Context: ctx, waiting: make(chan struct{})}
			go func() { second <- m.CheckFolder(wait, b) }()
			select {
			case <-wait.waiting:
			case err := <-second:
				t.Fatalf("second skipped settlement: %v", err)
			}
			release()
			testutil.FailErr(t, "first folder", <-first)
			testutil.FailErr(t, "second folder", <-second)
			if got := f.script.calls()[before:]; len(got) != 1 || got[0] != "earlier" {
				t.Fatalf("settled %v", got)
			}
		})
	}
}

func holdSettlement(started, finish chan struct{}) func(adapter.RecordedConnection) {
	signal := sync.OnceFunc(func() { close(started) })
	return func(adapter.RecordedConnection) {
		signal()
		<-finish
	}
}

func TestShutdownDrainsWorkerRecovery(t *testing.T) {
	for _, startup := range []bool{true, false} {
		t.Run(map[bool]string{true: "startup", false: "use"}[startup], func(t *testing.T) {
			ctx := t.Context()
			f := newEngineFixture(t)
			manager := f.engine.Workspace
			root := interruptedCopy(t, f, "closing")
			testutil.FailErr(t, "create worker", os.MkdirAll(root, 0o750))
			dir := filepath.Join(f.engine.BranchRoot, ".adapter", "project", "prior")
			testutil.FailErr(t, "record connection", adapter.WriteRecordedConnection(dir, adapter.RecordedConnection{
				AdapterID: adapter.AdapterFUSELinux, ViewID: "prior", RootID: fixtureRootID,
				MountPath: root, FSName: "prior", DevMajorMinor: "0:999",
				Server: adapter.ProcessIdentity{PID: 1 << 30, Started: 1},
			}))
			if !startup {
				f.script.set(adapter.ConnectionServerAlive)
				_, err := manager.RecoverWorkerViews(ctx)
				testutil.FailErr(t, "discover held connection", err)
			}
			started, canceled, finish := make(chan struct{}), make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(finish) })
			defer release()
			f.script.onContext = func(life context.Context) {
				close(started)
				<-life.Done()
				close(canceled)
				<-finish
			}
			use := make(chan error, 1)
			go func() {
				if startup {
					_, err := manager.RecoverWorkerViews(ctx)
					use <- err
					return
				}
				use <- manager.CheckFolder(ctx, root)
			}()
			select {
			case <-started:
			case err := <-use:
				t.Fatalf("missed connection: %v", err)
			}
			closed := make(chan struct{})
			go func() {
				manager.CloseRecovery()
				close(closed)
			}()
			select {
			case <-closed:
				t.Fatal("closed while the adapter was in use")
			case <-canceled:
			}
			if err := manager.CheckFolder(ctx, root); !errors.Is(err, context.Canceled) {
				t.Fatalf("accepted during close: %v", err)
			}
			release()
			<-closed
			if err := <-use; !errors.Is(err, context.Canceled) {
				t.Fatalf("interrupted settlement: %v", err)
			}
			before := len(f.script.calls())
			f.script.onContext = nil
			f.script.set(adapter.ConnectionDetached)
			next := f.boot().Workspace
			_, err := next.RecoverWorkerViews(ctx)
			testutil.FailErr(t, "restart", err)
			testutil.FailErr(t, "use after restart", next.CheckFolder(ctx, root))
			if got := f.script.calls()[before:]; len(got) != 1 || got[0] != "prior" {
				t.Fatalf("restart settled %v", got)
			}
		})
	}
}
