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
	f.script.onSettle = func(adapter.RecordedConnection) {
		close(started)
		<-finish
	}
	lease := func(job string) error {
		_, held, _, err := f.engine.Queue.Branches.EnsureWorkerBranch(ctx, job)
		if held != nil {
			held.Release()
		}
		return err
	}
	first := make(chan error, 1)
	go func() { first <- lease(id) }()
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
	testutil.FailErr(t, "lease unrelated worker", lease(peer))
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
	testutil.FailErr(t, "returning lease", <-first)
	testutil.FailErr(t, "second use", <-second)
}
