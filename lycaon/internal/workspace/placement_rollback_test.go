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

func TestPlacementRefusesToReplaceAnOccupiedBranch(t *testing.T) {
	volume, ran := testvolume.Shared(t, testvolume.Movable)
	if ran {
		return
	}
	project := volume.Dir(t, "source")
	writeTree(t, project, map[string]string{"file": "source"})
	f := newPlacementFixture(t, Filesystem{CloneFile: testvolume.CopyAsClone})
	binding, err := f.mgr.CreateWorkerWorkspace(t.Context(), project, "occupied")
	testutil.FailErr(t, "create worker", err)
	writeTree(t, binding.Root, map[string]string{"file": "worker edit"})
	logical := f.mgr.jobRoot(project, binding.ID)
	meta := jobMetaPath(enginepaths.MetaDirForBranchRoot(binding.Root))
	mirror := jobMetaPath(enginepaths.MetaDirForBranchRoot(logical))
	release, err := AcquireBranchUse(t.Context(), f.state, binding.Root)
	testutil.FailErr(t, "lease worker", err)
	release()
	files := map[string]os.FileInfo{}
	for _, name := range []string{mirror, binding.Root + branchUseLockSuffix, binding.Root + provisionLockSuffix, logical + provisionLockSuffix} {
		files[name], err = os.Lstat(name)
		testutil.FailErr(t, "record original file", err)
	}
	owner, found, err := workerplacement.BranchFolder(f.state, binding.Root)
	if !found || err != nil {
		t.Fatalf("missing placement: %v", err)
	}
	testutil.FailErr(t, "save original layout", os.Rename(meta, meta+".good"))
	for _, damaged := range []bool{true, false} {
		if damaged {
			testutil.FailErr(t, "corrupt layout", os.WriteFile(meta, []byte("{"), 0o600))
		} else {
			testutil.FailErr(t, "remove layout", os.Remove(meta))
		}
		_, err := f.mgr.CreateWorkerWorkspace(t.Context(), project, binding.ID)
		if err == nil || !damaged && !errors.Is(err, ErrBranchInUse) {
			t.Fatalf("retry with damaged=%t: %v", damaged, err)
		}
		kept, found, err := workerplacement.BranchFolder(f.state, binding.Root)
		if err != nil || !found || kept.ID != owner.ID {
			t.Fatalf("registration changed: %+v %v", kept, err)
		}
		for name, info := range files {
			if now, err := os.Lstat(name); err != nil || !os.SameFile(now, info) {
				t.Fatalf("replaced original file %s: %v", name, err)
			}
		}
	}
	testutil.FailErr(t, "restore layout", os.Rename(meta+".good", meta))
	reused, err := f.mgr.CreateWorkerWorkspace(t.Context(), project, binding.ID)
	testutil.FailErr(t, "find original worker", err)
	data, err := os.ReadFile(filepath.Join(reused.Root, "file"))
	if err != nil || reused.Root != binding.Root || string(data) != "worker edit" {
		t.Fatalf("wrong worker after retry: %s data=%q err=%v", reused.Root, data, err)
	}
	testutil.FailErr(t, "finish worker", f.mgr.DestroyWorkerWorkspace(t.Context(), reused))
}

func TestPlacementRollbackAfterSkeletonCreation(t *testing.T) {
	volume, ran := testvolume.Shared(t, testvolume.Movable)
	if ran {
		return
	}
	project := volume.Dir(t, "source")
	writeTree(t, project, map[string]string{"file": "base"})
	for _, resume := range []bool{false, true} {
		f := newPlacementFixture(t, Filesystem{CloneFile: testvolume.CopyAsClone})
		logical := f.mgr.jobRoot(project, "worker")
		var lock string
		var prior os.FileInfo
		if resume {
			roots := []projectroot.RootRef{{ID: projectroot.SingleRootID, Label: "source", Path: project, IsPrimary: true}}
			decision, err := f.mgr.decidePlacement(t.Context(), logical, roots, roots)
			testutil.FailErr(t, "reserve worker", err)
			lock = enginepaths.JobBranchDir(decision.Base, project, "worker") + provisionLockSuffix
			testutil.FailErr(t, "create parent", os.MkdirAll(filepath.Dir(lock), 0o700))
			testutil.FailErr(t, "save original lock", os.WriteFile(lock, nil, 0o600))
			prior, err = os.Lstat(lock)
			testutil.FailErr(t, "identify lock", err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		interrupted := false
		ctx = WithPreparationReporter(ctx, func(p PreparationProgress) {
			if p.Stage == "branch_created" {
				interrupted = true
				cancel()
			}
		})
		_, err := f.mgr.CreateWorkerWorkspace(ctx, project, "worker")
		cancel()
		if err == nil || !interrupted {
			t.Fatalf("snapshot cancellation resume=%t: %v", resume, err)
		}
		physical, placed, err := workerplacement.PhysicalBranchRoot(f.state, enginepaths.ProjectKey(project), "worker")
		if err != nil || placed != resume {
			t.Fatalf("placement after failure resume=%t: placed=%t err=%v", resume, placed, err)
		}
		for _, path := range []string{logical, physical, enginepaths.MetaDirForBranchRoot(logical), enginepaths.MetaDirForBranchRoot(physical)} {
			if _, err := os.Lstat(path); !os.IsNotExist(err) {
				t.Fatalf("unexpected entry after cancellation: %s: %v", path, err)
			}
		}
		if resume {
			now, err := os.Lstat(lock)
			if err != nil || !os.SameFile(now, prior) {
				t.Fatalf("original lock missing after rollback: %v", err)
			}
		} else if r, err := workerplacement.Load(f.state); err != nil || len(r.Folders) != 0 || len(r.Branches) != 0 {
			t.Fatalf("new placement left behind: %+v %v", r, err)
		}
		retry, err := f.mgr.CreateWorkerWorkspace(t.Context(), project, "worker")
		testutil.FailErr(t, "retry after canceled snapshot", err)
		testutil.FailErr(t, "finish worker", f.mgr.DestroyWorkerWorkspace(t.Context(), retry))
	}
}
