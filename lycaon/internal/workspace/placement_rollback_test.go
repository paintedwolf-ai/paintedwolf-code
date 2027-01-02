//go:build darwin || linux

package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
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
	if _, err := f.mgr.CreateWorkerWorkspace(t.Context(), project, binding.ID); !errors.Is(err, ErrBranchInUse) {
		t.Fatalf("a complete layout alone authorized another claim: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(binding.Root, "file"))
	if err != nil || string(data) != "worker edit" {
		t.Fatalf("original worker after refused claim: data=%q err=%v", data, err)
	}
	if err := f.mgr.DestroyWorkerWorkspace(t.Context(), binding); !errors.Is(err, ErrBranchRetained) || errors.Is(err, errPublishedCopy) {
		t.Fatalf("release with unpublished edit: %v", err)
	}
	edit := filepath.Join(binding.Root, "file")
	if kept, err := os.ReadFile(edit); err != nil || string(kept) != "worker edit" {
		t.Fatalf("unpublished edit after release: %q err=%v", kept, err)
	}
	testutil.FailErr(t, "undo worker edit", os.WriteFile(edit, []byte("source"), 0o644))
	testutil.FailErr(t, "finish worker", f.mgr.DestroyWorkerWorkspace(t.Context(), binding))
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
			decision, err := f.mgr.placement.decidePlacement(t.Context(), logical, roots, roots)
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

func TestPlacementRollbackBeforeSnapshot(t *testing.T) {
	volume, ran := testvolume.Shared(t, testvolume.Movable)
	if ran {
		return
	}
	project := volume.Dir(t, "source")
	writeTree(t, project, map[string]string{"file": "base"})
	for _, point := range []string{"outside", "lock", "mirror", "layout", "retired"} {
		for _, resume := range []bool{false, true} {
			checkPlacementFailure(t, project, point, resume)
		}
	}
}

func checkPlacementFailure(t *testing.T, project, point string, resume bool) {
	t.Helper()
	f := newPlacementFixture(t, Filesystem{CloneFile: testvolume.CopyAsClone})
	layout := SandboxLayout{Roots: []projectroot.RootRef{{ID: projectroot.SingleRootID, Label: "source", Path: project, IsPrimary: true}}}
	const job = "rollback"
	logical := f.mgr.jobRoot(project, job)
	lock, err := acquireWorkspaceProvisionLock(t.Context(), f.state, logical)
	testutil.FailErr(t, "acquire logical lock", err)
	defer lock.close()
	decide := func() workerplacement.Decision {
		decision, err := f.mgr.placement.decidePlacement(t.Context(), logical, layout.Roots, layout.Roots)
		testutil.FailErr(t, "decide placement", err)
		if decision.Folder == nil {
			t.Fatal("expected placement")
		}
		return decision
	}
	decision := decide()
	if resume {
		decision = decide()
	}
	root := enginepaths.JobBranchDir(decision.Base, project, job)
	sources := layout
	var obstacle string
	switch point {
	case "retired":
		testutil.FailErr(t, "unlink logical lock", os.Remove(logical+provisionLockSuffix))
		retry, err := acquireWorkspaceProvisionLock(t.Context(), f.state, logical)
		testutil.FailErr(t, "replace logical lock", err)
		defer retry.close()
		if held := decide(); held.Folder.ID != decision.Folder.ID {
			t.Fatalf("retry lost original placement: %+v", held)
		}
		if err := f.mgr.rollbackPreparation(t.Context(), decision, lock, nil, nil, nil, job); !errors.Is(err, ErrBranchInUse) {
			t.Fatalf("rollback with retired lock: %v", err)
		}
		owner, placed, err := workerplacement.BranchFolder(f.state, root)
		if err != nil || !placed || owner.ID != decision.Folder.ID {
			t.Fatalf("retry registration removed: %+v err=%v", owner, err)
		}
		testutil.FailErr(t, "verify replacement lock", checkHeldLock(retry.project, retry.file))
		return
	case "outside":
		sources = SandboxLayout{Roots: []projectroot.RootRef{{Path: decision.Folder.Path}}}
	case "lock":
		obstacle = root + provisionLockSuffix
	case "mirror":
		obstacle = enginepaths.MetaDirForBranchRoot(logical)
	case "layout":
		layout = SandboxLayout{}
	}
	if obstacle != "" {
		testutil.FailErr(t, "create obstacle parent", os.MkdirAll(filepath.Dir(obstacle), 0o700))
		testutil.FailErr(t, "create obstacle", os.Symlink("foreign", obstacle))
	}
	_, err = f.mgr.prepareReserved(t.Context(), lock, root, layout, sources, "", decision)
	if err == nil {
		t.Fatalf("expected %s failure, resume=%t", point, resume)
	}
	if obstacle != "" {
		if target, err := os.Readlink(obstacle); err != nil || target != "foreign" {
			t.Fatalf("replaced %s obstacle: %q err=%v", point, target, err)
		}
		testutil.FailErr(t, "remove obstacle", os.Remove(obstacle))
	}
	owner, placed, err := workerplacement.BranchFolder(f.state, root)
	if err != nil || resume != placed || placed && owner.ID != decision.Folder.ID {
		t.Fatalf("%s failure resume=%t placed=%t owner=%+v err=%v", point, resume, placed, owner, err)
	}
	for _, path := range []string{root, logical, root + provisionLockSuffix, logical + provisionLockSuffix,
		enginepaths.MetaDirForBranchRoot(logical), enginepaths.MetaDirForBranchRoot(root)} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("%s failure resume=%t left %q: %v", point, resume, path, err)
		}
	}
}

func TestPlacementRollbackDoesNotUnlinkAReplacementLock(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "worker")
	lock, err := acquireWorkspaceProvisionLock(t.Context(), dir, root)
	testutil.FailErr(t, "acquire provision lock", err)
	old, err := openBranchLock(lock.project, "worker"+provisionLockSuffix)
	testutil.FailErr(t, "open waiting lock", err)
	defer func() { _ = old.Close() }()
	path := root + provisionLockSuffix
	testutil.FailErr(t, "retire lock", os.Remove(path))
	current, err := acquireWorkspaceProvisionLock(t.Context(), dir, root)
	testutil.FailErr(t, "take replacement lock", err)
	defer current.close()
	if err := lock.removeCreated(); !errors.Is(err, ErrBranchInUse) {
		t.Fatalf("replacement lock was not protected: %v", err)
	}
	lock.close()
	if release, err := waitForProvisionLock(t.Context(), current.project, old); !errors.Is(err, ErrBranchInUse) {
		if release != nil {
			release()
		}
		t.Fatalf("waiter admitted on retired lock: %v", err)
	}
	if file, err := tryBranchFile(current.project, "worker"+provisionLockSuffix); !errors.Is(err, ErrBranchInUse) {
		if file != nil {
			_ = file.Close()
		}
		t.Fatalf("replacement lock lost its exclusion: %v", err)
	}
}

func TestPlacementHeldMetadataDistinguishesAbsence(t *testing.T) {
	for _, kind := range []string{"absent", "dangling", "pipe"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			path := jobMetaPath(dir)
			switch kind {
			case "dangling":
				testutil.FailErr(t, "link metadata", os.Symlink("missing", path))
			case "pipe":
				testutil.FailErr(t, "create FIFO", syscall.Mkfifo(path, 0o600))
			}
			root, err := os.OpenRoot(dir)
			testutil.FailErr(t, "open metadata parent", err)
			defer func() { _ = root.Close() }()
			_, err = loadHeldMeta(root)
			if err == nil || errors.Is(err, os.ErrNotExist) != (kind == "absent") {
				t.Fatalf("metadata %s: %v", kind, err)
			}
		})
	}
}

func TestPlacementPreservesNoncanonicalSiblings(t *testing.T) {
	volume, ran := testvolume.Shared(t, testvolume.Movable)
	if ran {
		return
	}
	project := volume.Dir(t, "source")
	writeTree(t, project, map[string]string{"file": "source"})
	f := newPlacementFixture(t, Filesystem{CloneFile: testvolume.CopyAsClone})
	ctx := t.Context()
	binding, err := f.mgr.CreateWorkerWorkspace(ctx, project, "job")
	testutil.FailErr(t, "prepare placed worker", err)
	logical := f.mgr.jobRoot(project, binding.ID)
	mirror := jobMetaPath(enginepaths.MetaDirForBranchRoot(logical))
	original, err := os.Lstat(mirror)
	testutil.FailErr(t, "identify mirror", err)
	owner, ok, err := workerplacement.BranchFolder(f.state, binding.Root)
	if err != nil || !ok {
		t.Fatalf("missing placement: %v", err)
	}
	keep := func(context.Context) (map[string]struct{}, error) {
		return map[string]struct{}{binding.ID: {}}, nil
	}
	settle := func(_ context.Context, b *Binding) (FolderRelease, error) {
		t.Errorf("attempted settlement for %q at %q", b.ID, b.Root)
		return FolderRelease{}, nil
	}
	var siblings []string
	for _, path := range []string{binding.Root, logical} {
		parent := filepath.Dir(path)
		for _, name := range []string{" job", "job ", "job .meta", "job.meta ", "job\t.meta"} {
			dir := filepath.Join(parent, name)
			testutil.FailErr(t, "seed sibling directory", os.Mkdir(dir, 0o700))
			siblings = append(siblings, dir)
		}
		for _, name := range []string{"job .use.lock", "job\t.provision.lock", "job.use.lock ", " job.provision.lock"} {
			file := filepath.Join(parent, name)
			testutil.FailErr(t, "seed sibling lock", os.WriteFile(file, nil, 0o600))
			siblings = append(siblings, file)
		}
	}
	trees, err := ListJobTrees(ctx, f.mgr.placement.branchRoot)
	testutil.FailErr(t, "inventory siblings", err)
	if len(trees) != 1 || trees[0].Root != binding.Root {
		t.Errorf("unexpected inventory: %+v", trees)
	}
	if n, err := ReconcileStaleSandboxes(ctx, f.mgr.placement.branchRoot, project, settle, testutil.AllBut(keep)); err != nil || n != 0 {
		t.Errorf("live sweep removed=%d err=%v", n, err)
	}
	if n, err := ReconcileSandboxRoots(ctx, f.mgr.placement.branchRoot, nil, settle, testutil.AllBut(keep)); err != nil || n != 0 {
		t.Errorf("detached sweep removed=%d err=%v", n, err)
	}
	for _, path := range siblings {
		if _, err := os.Lstat(path); err != nil {
			t.Errorf("lost sibling %q: %v", path, err)
		}
	}
	if now, err := os.Lstat(mirror); err != nil || !os.SameFile(original, now) {
		t.Errorf("lost logical metadata: %v", err)
	}
	if now, ok, err := workerplacement.BranchFolder(f.state, binding.Root); err != nil || !ok || now.ID != owner.ID {
		t.Errorf("lost placement: %+v err=%v", now, err)
	}
	if data, err := os.ReadFile(filepath.Join(binding.Root, "file")); err != nil || string(data) != "source" {
		t.Fatalf("lost retained worker: %q err=%v", data, err)
	}
}
