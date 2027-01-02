//go:build darwin || linux

package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testvolume"
	"github.com/lycaon/lycaon/internal/workerplacement"
)

func TestPlacementResumesBeforeFirstWorkerFile(t *testing.T) {
	volume, ran := testvolume.Shared(t, testvolume.Movable)
	if ran {
		return
	}
	project := volume.Dir(t, "project")
	writeTree(t, project, map[string]string{"file": "base"})
	filesystem := Filesystem{CloneFile: testvolume.CopyAsClone}
	before := newPlacementFixture(t, filesystem)
	roots := []projectroot.RootRef{{ID: projectroot.SingleRootID, Label: "source", Path: project, IsPrimary: true}}
	logical := before.mgr.jobRoot(project, "interrupted")
	placement, err := before.mgr.placement.decidePlacement(t.Context(), logical, roots, roots)
	testutil.FailErr(t, "reserve before interruption", err)
	if placement.Folder == nil {
		t.Fatal("expected a second volume placement")
	}
	root := enginepaths.JobBranchDir(placement.Base, project, "interrupted")
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Fatalf("worker folder before preparation: %v", err)
	}
	after := placementFixtureAt(t, before.state, filesystem)
	other, err := after.mgr.CreateWorkerWorkspace(t.Context(), project, "other")
	testutil.FailErr(t, "create other worker", err)
	testutil.FailErr(t, "finish other worker", after.mgr.DestroyWorkerWorkspace(t.Context(), other))
	if !workerplacement.Reachable(*placement.Folder) {
		t.Fatal("interrupted placement disappeared when the other worker finished")
	}
	resumed, err := after.mgr.CreateWorkerWorkspace(t.Context(), project, "interrupted")
	testutil.FailErr(t, "resume preparation", err)
	data, err := os.ReadFile(filepath.Join(resumed.Root, "file"))
	if resumed.Root != root || err != nil || string(data) != "base" {
		t.Fatalf("resumed at %q, want %q with base file, got %q err=%v", resumed.Root, root, data, err)
	}
	testutil.FailErr(t, "finish resumed worker", after.mgr.DestroyWorkerWorkspace(t.Context(), resumed))
	if _, err := os.Lstat(placement.Folder.Path); !os.IsNotExist(err) {
		t.Fatalf("placement after last user: %v", err)
	}
}

func TestPlacementOtherDiskAtSameMountPoint(t *testing.T) {
	volume, ran := testvolume.Shared(t, testvolume.Movable)
	if ran {
		return
	}
	project := volume.Dir(t, "project")
	writeTree(t, project, map[string]string{"file": "base"})
	f := newPlacementFixture(t, Filesystem{CloneFile: testvolume.CopyAsClone})
	old, err := f.mgr.CreateWorkerWorkspace(t.Context(), project, "first")
	testutil.FailErr(t, "start on first disk", err)
	folder := enginepaths.WorkerPlacementFolderOf(old.Root)
	if folder == "" {
		t.Fatal("expected a placed branch")
	}
	writeTree(t, old.Root, map[string]string{"edit": "first"})
	testutil.FailErr(t, "take first disk away", os.Rename(folder, folder+".first"))
	next, err := f.mgr.CreateWorkerWorkspace(t.Context(), project, "second")
	testutil.FailErr(t, "start on second disk", err)
	if enginepaths.WorkerPlacementFolderOf(next.Root) != folder {
		t.Fatalf("second worker moved to %s", next.Root)
	}
	if _, err := AcquireBranchUse(t.Context(), f.state, old.Root); !errors.Is(err, ErrBranchVolumeUnavailable) {
		t.Fatalf("first worker lease on second disk: %v", err)
	}
	TouchBranchUse(f.state, old.Root)
	if _, err := os.Lstat(enginepaths.MetaDirForBranchRoot(old.Root)); !os.IsNotExist(err) {
		t.Fatalf("unexpected metadata on second disk: %v", err)
	}
	if err := f.mgr.DestroyWorkerWorkspace(t.Context(), old); !errors.Is(err, ErrBranchVolumeUnavailable) {
		t.Fatalf("destroy first worker on second disk: %v", err)
	}
	// The second disk may even have a tree and metadata at the old job's address.
	testutil.FailErr(t, "unrelated tree", os.Mkdir(old.Root, 0o700))
	trees, err := ListJobTrees(t.Context(), f.mgr.placement.branchRoot)
	testutil.FailErr(t, "list both disks", err)
	if len(trees) != 2 || trees[0].Root != old.Root || trees[0].Presence != VolumeUnavailable || trees[1].Root != next.Root || trees[1].Presence != TreePresent {
		t.Errorf("wrong placement inventory: %+v", trees)
	}
	testutil.FailErr(t, "remove unrelated tree", os.Remove(old.Root))
	meta := enginepaths.MetaDirForBranchRoot(old.Root)
	writeTree(t, meta, map[string]string{"foreign": "kept"})
	removed, err := ReconcileStaleSandboxes(t.Context(), f.mgr.placement.branchRoot, project, nil, testutil.AllBut(func(context.Context) (map[string]struct{}, error) {
		return map[string]struct{}{"second": {}}, nil
	}))
	foreign := filepath.Join(meta, "foreign")
	body, readErr := os.ReadFile(foreign)
	if err != nil || removed != 0 || readErr != nil || string(body) != "kept" {
		t.Fatalf("foreign metadata after sweep: removed=%d err=%v data=%q read=%v", removed, err, body, readErr)
	}
	testutil.FailErr(t, "remove foreign file", os.Remove(foreign))
	testutil.FailErr(t, "remove unrelated metadata", os.Remove(meta))
	testutil.FailErr(t, "finish second worker", f.mgr.DestroyWorkerWorkspace(t.Context(), next))
	testutil.FailErr(t, "return first disk", os.Rename(folder+".first", folder))
	release, err := AcquireBranchUse(t.Context(), f.state, old.Root)
	testutil.FailErr(t, "lease first worker", err)
	data, err := os.ReadFile(filepath.Join(old.Root, "edit"))
	release()
	if err != nil || string(data) != "first" {
		t.Fatalf("first worker edit: %q err=%v", data, err)
	}
	if err := f.mgr.DestroyWorkerWorkspace(t.Context(), old); !errors.Is(err, ErrBranchRetained) || errors.Is(err, errPublishedCopy) {
		t.Fatalf("release with unpublished edit: %v", err)
	}
	edit := filepath.Join(old.Root, "edit")
	if kept, err := os.ReadFile(edit); err != nil || string(kept) != "first" {
		t.Fatalf("unpublished edit after release: %q err=%v", kept, err)
	}
	testutil.FailErr(t, "undo worker edit", os.Remove(edit))
	testutil.FailErr(t, "finish first worker", f.mgr.DestroyWorkerWorkspace(t.Context(), old))
}

func TestPlacementSweepLosesItsFolderDuringSettlement(t *testing.T) {
	volume, ran := testvolume.Shared(t, testvolume.Movable)
	if ran {
		return
	}
	project := volume.Dir(t, "project")
	writeTree(t, project, map[string]string{"file": "base"})
	for _, replaceProject := range []bool{false, true} {
		f := newPlacementFixture(t, Filesystem{CloneFile: testvolume.CopyAsClone})
		binding, err := f.mgr.CreateWorkerWorkspace(t.Context(), project, "worker")
		testutil.FailErr(t, "start worker", err)
		folder := enginepaths.WorkerPlacementFolderOf(binding.Root)
		if folder == "" {
			t.Fatal("expected a placed branch")
		}
		registered, found, err := workerplacement.BranchFolder(f.state, binding.Root)
		if err != nil || !found {
			t.Fatalf("original placement missing: %v", err)
		}
		address := folder
		if replaceProject {
			address = filepath.Dir(binding.Root)
		}
		swapped := false
		settle := func(_ context.Context, b *Binding) (FolderRelease, error) {
			root := b.Root
			if root != binding.Root {
				t.Fatalf("attempted to settle a mirror at %q instead of %q", root, binding.Root)
			}
			testutil.FailErr(t, "disconnect", os.Rename(address, address+".original"))
			if replaceProject {
				testutil.FailErr(t, "create sibling", os.Mkdir(address+".other", 0o700))
				testutil.FailErr(t, "substitute link", os.Symlink(filepath.Base(address)+".other", address))
			}
			writeTree(t, binding.Root, map[string]string{"foreign": "untouched"})
			swapped = true
			return FolderRelease{}, nil
		}
		load := func(context.Context) (map[string]struct{}, error) { return nil, nil }
		var removed int
		if replaceProject {
			removed, err = ReconcileSandboxRoots(t.Context(), f.mgr.placement.branchRoot, nil, settle, testutil.AllBut(load))
		} else {
			removed, err = ReconcileStaleSandboxes(t.Context(), f.mgr.placement.branchRoot, project, settle, testutil.AllBut(load))
		}
		data, readErr := os.ReadFile(filepath.Join(binding.Root, "foreign"))
		if !swapped || !errors.Is(err, ErrBranchVolumeUnavailable) || removed != 0 || readErr != nil || string(data) != "untouched" {
			t.Errorf("sweep after swap (project=%t): swapped=%t removed=%d err=%v data=%q read=%v", replaceProject, swapped, removed, err, data, readErr)
		}
		kept, found, err := workerplacement.BranchFolder(f.state, binding.Root)
		if err != nil || !found || kept.ID != registered.ID {
			t.Fatalf("registration changed during settlement: got %+v err=%v", kept, err)
		}
		testutil.FailErr(t, "disconnect replacement", os.RemoveAll(address))
		if replaceProject {
			testutil.FailErr(t, "remove sibling", os.RemoveAll(address+".other"))
		}
		testutil.FailErr(t, "reconnect", os.Rename(address+".original", address))
		restored, placed, err := workerplacement.PhysicalBranchRoot(f.state, enginepaths.ProjectKey(project), "worker")
		if err != nil || !placed || restored != binding.Root {
			t.Fatalf("worker address after reconnect: got %s placed=%t err=%v", restored, placed, err)
		}
		release, err := AcquireBranchUse(t.Context(), f.state, restored)
		testutil.FailErr(t, "lease restored branch", err)
		data, err = os.ReadFile(filepath.Join(restored, "file"))
		release()
		if err != nil || string(data) != "base" {
			t.Fatalf("original tree changed: data=%q err=%v", data, err)
		}
		testutil.FailErr(t, "finish worker", f.mgr.DestroyWorkerWorkspace(t.Context(), binding))
	}
}

func TestPlacementDistinguishesUnansweredEntries(t *testing.T) {
	base := t.TempDir()
	entries := classifyProjectEntries([]string{"lost", "dead", "healthy", "blocked.meta"}, func(name string) (os.FileInfo, error) {
		switch name {
		case "lost":
			return os.Lstat(filepath.Join(base, name))
		case "dead":
			return nil, &os.PathError{Op: "stat", Path: name, Err: context.DeadlineExceeded}
		case "blocked.meta":
			return nil, os.ErrPermission
		default:
			return os.Stat(base)
		}
	})
	if len(entries) != 3 || entries[0] != (projectDirectory{name: "dead", unavailable: true}) ||
		entries[1] != (projectDirectory{name: "healthy"}) || entries[2] != (projectDirectory{name: "blocked.meta", unavailable: true}) {
		t.Fatalf("unexpected discovery candidates: %+v", entries)
	}
}

func TestDiscardRechecksBindingBeforeRemoval(t *testing.T) {
	fixture := newPlacementFixture(t, Filesystem{})
	source := t.TempDir()
	roots := []projectroot.RootRef{{ID: projectroot.SingleRootID, Label: "source", Path: source, IsPrimary: true}}
	root := fixture.mgr.jobRoot(source, "unbound")
	writeTree(t, root, map[string]string{"edit": "kept"})
	changed := errors.New("another caller recorded this binding")
	err := fixture.mgr.DiscardUnboundBranch(t.Context(), roots, projectroot.SingleRootID, "unbound", func(context.Context) error {
		if lock := branchUseLock(root); lock.TryRLock() {
			lock.RUnlock()
			t.Fatal("branch became usable during confirmation")
		}
		return changed
	})
	if !errors.Is(err, changed) {
		t.Fatalf("expected the binding refusal, got %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(root, "edit"))
	if err != nil || string(raw) != "kept" {
		t.Fatalf("refused discard lost work: %q, %v", raw, err)
	}
}
