package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerplacement"
)

func TestRemoveBranchLocksBoundary(t *testing.T) {
	dir := t.TempDir()
	branchRoot := filepath.Join(dir, "job-1")
	testutil.FailErr(t, "mkdir branchRoot", os.MkdirAll(branchRoot, 0o755))
	useLock := branchRoot + branchUseLockSuffix
	provLock := branchRoot + provisionLockSuffix
	sibling := filepath.Join(dir, "keep-me.txt")
	for _, p := range []string{useLock, provLock, sibling} {
		testutil.FailErr(t, "write "+filepath.Base(p), os.WriteFile(p, []byte("x"), 0o644))
	}

	project, err := os.OpenRoot(dir)
	testutil.FailErr(t, "hold project", err)
	defer func() { _ = project.Close() }()
	locks, err := tryBranchRemoval(project, branchRoot)
	testutil.FailErr(t, "hold locks", err)
	defer locks.close()
	testutil.FailErr(t, "withdraw locks", locks.removeHeldLocks())

	if _, err := os.Stat(useLock); !os.IsNotExist(err) {
		t.Fatalf("use lock not removed: %v", err)
	}
	if _, err := os.Stat(provLock); !os.IsNotExist(err) {
		t.Fatalf("provision lock not removed: %v", err)
	}
	if _, err := os.Stat(sibling); err != nil {
		t.Fatalf("removeBranchLocks touched unrelated sibling: %v", err)
	}
	if _, err := os.Stat(branchRoot); err != nil {
		t.Fatalf("removeBranchLocks touched branchRoot: %v", err)
	}
}

func TestDestroyWorkerWorkspaceBoundaries(t *testing.T) {
	ctx := context.Background()
	stateRoot := t.TempDir()
	mgr := &Manager{placement: branchPlacement{stateRoot: stateRoot, branchRoot: enginepaths.WorkerBranchesRootUnder(stateRoot)}}

	// Negative: nil or empty binding is a safe no-op.
	testutil.FailErr(t, "destroy nil binding", mgr.DestroyWorkerWorkspace(ctx, nil))
	testutil.FailErr(t, "destroy empty binding", mgr.DestroyWorkerWorkspace(ctx, &Binding{}))

	// Positive: destroys engine-owned branch root, meta dir, and lock files while preserving siblings.
	branchesRoot := enginepaths.WorkerBranchesRootUnder(stateRoot)
	branchRoot := filepath.Join(branchesRoot, "proj-a", "job-1")
	metaDir := enginepaths.MetaDirForBranchRoot(branchRoot)
	siblingBranch := filepath.Join(branchesRoot, "proj-a", "job-2")
	for _, d := range []string{branchRoot, metaDir, siblingBranch} {
		testutil.FailErr(t, "mkdir "+d, os.MkdirAll(d, 0o755))
	}
	testutil.FailErr(t, "write lock", os.WriteFile(branchRoot+branchUseLockSuffix, []byte("l"), 0o644))

	testutil.FailErr(t, "DestroyWorkerWorkspace", mgr.DestroyWorkerWorkspace(ctx, &Binding{Root: branchRoot}))
	if _, err := os.Stat(branchRoot); !os.IsNotExist(err) {
		t.Fatalf("branchRoot still exists: %v", err)
	}
	if _, err := os.Stat(metaDir); !os.IsNotExist(err) {
		t.Fatalf("metaDir still exists: %v", err)
	}
	if _, err := os.Stat(siblingBranch); err != nil {
		t.Fatalf("DestroyWorkerWorkspace touched sibling branch: %v", err)
	}
}

func TestForgetPlacedBranchBoundaries(t *testing.T) {
	ctx := context.Background()
	stateRoot := t.TempDir()

	// Negative: non-placed branchRoot (not under WorkerPlacementFolderOf) is a no-op and preserves state meta.
	nonPlaced := filepath.Join(stateRoot, "not-placed", "proj-a", "job-1")
	logical := filepath.Join(enginepaths.WorkerBranchesRootUnder(stateRoot), "proj-a", "job-1")
	logicalMeta := enginepaths.MetaDirForBranchRoot(logical)
	testutil.FailErr(t, "mkdir logicalMeta", os.MkdirAll(logicalMeta, 0o755))
	testutil.FailErr(t, "forget non-placed", forgetPlacedBranch(ctx, stateRoot, nonPlaced))
	if _, err := os.Stat(logicalMeta); err != nil {
		t.Fatalf("forgetPlacedBranch removed meta for non-placed path: %v", err)
	}

	// An address alone cannot authorize cleanup without its registered volume.
	placedFolder := filepath.Join(t.TempDir(), enginepaths.WorkerPlacementDirName(os.Getuid(), stateRoot))
	placedBranch := filepath.Join(placedFolder, enginepaths.WorkerBranchesDirName, "proj-a", "job-1")
	if err := forgetPlacedBranch(ctx, stateRoot, placedBranch); !errors.Is(err, ErrBranchVolumeUnavailable) {
		t.Fatalf("unregistered placement: %v", err)
	}
	if _, err := os.Stat(logicalMeta); err != nil {
		t.Fatalf("lost unverified logical metadata: %v", err)
	}
}

func TestPlacedMirrorReleasePreservesUnverifiedLogicalData(t *testing.T) {
	for _, variant := range []string{"mirror", "attached", "detached", "invalid", "other project", "other view", "linked", "completed", "completed attached", "physical", "physical direct", "physical detached"} {
		t.Run(variant, func(t *testing.T) {
			ctx := t.Context()
			state, project := t.TempDir(), t.TempDir()
			branches := enginepaths.WorkerBranchesRootUnder(state)
			const job = "prior"
			key := enginepaths.ProjectKey(project)
			folder := workerplacement.Folder{ID: "volume", Path: filepath.Join(t.TempDir(), enginepaths.WorkerPlacementDirName(os.Getuid(), state))}
			registry, err := workerplacement.Load(state)
			testutil.FailErr(t, "new registry", err)
			registry.Folders = []workerplacement.Folder{folder}
			registry.Branches[workerplacement.BranchKey(key, job)] = folder.ID
			testutil.FailErr(t, "create placement", os.Mkdir(folder.Path, 0o700))
			marker := []byte(`{"format_version":1,"id":"volume"}`)
			testutil.FailErr(t, "mark placement", os.WriteFile(filepath.Join(folder.Path, "placement.json"), marker, 0o600))
			if !workerplacement.Reachable(folder) {
				t.Fatal("placement marker was not readable")
			}
			if !strings.HasPrefix(variant, "physical") {
				registry.Branches[workerplacement.BranchKey(key, "other")] = folder.ID
			}
			raw, err := json.Marshal(registry)
			testutil.FailErr(t, "encode registry", err)
			testutil.FailErr(t, "write registry", os.WriteFile(filepath.Join(state, enginepaths.WorkerPlacementsFileName), raw, 0o600))
			physical, placed, err := workerplacement.PhysicalBranchRoot(state, key, job)
			if err != nil || !placed {
				t.Fatalf("placed=%v error=%v", placed, err)
			}
			metaDir := enginepaths.MetaDirForBranchRoot(enginepaths.JobBranchDir(branches, project, job))
			source := project
			if variant == "other project" || strings.HasPrefix(variant, "completed") {
				source = t.TempDir()
			}
			meta := jobMetaFromLayout(SandboxLayout{Roots: []projectroot.RootRef{{ID: "primary", Label: "repo", Path: source, IsPrimary: true}}})
			if strings.HasPrefix(variant, "completed") {
				meta.finishSnapshot()
			}
			if variant == "other view" {
				meta.ViewID = "someone-else"
			}
			if strings.HasPrefix(variant, "physical") {
				meta.finishSnapshot()
				testutil.FailErr(t, "write physical record", WriteJobMeta(enginepaths.MetaDirForBranchRoot(physical), meta))
				saved := filepath.Join(enginepaths.MetaDirForBranchRoot(physical), "saved")
				testutil.FailErr(t, "add private file", os.WriteFile(saved, []byte("work"), 0o600))
				checkLastPlacement(t, variant, state, branches, project, physical, saved)
				return
			}
			testutil.FailErr(t, "write mirror", WriteJobMeta(metaDir, meta))
			record := jobMetaPath(metaDir)
			switch variant {
			case "invalid":
				testutil.FailErr(t, "damage mirror", os.WriteFile(record, []byte("{"), 0o600))
			case "linked":
				target := filepath.Join(t.TempDir(), "elsewhere")
				testutil.FailErr(t, "move mirror", os.Rename(record, target))
				testutil.FailErr(t, "link mirror", os.Symlink(target, record))
			case "attached", "detached", "other project", "other view", "completed", "completed attached":
				testutil.FailErr(t, "write unrelated contents", os.WriteFile(filepath.Join(metaDir, "saved"), []byte("work"), 0o600))
			}
			logical := enginepaths.JobBranchDir(branches, project, job)
			locks := map[string]os.FileInfo{}
			for _, name := range []string{logical + provisionLockSuffix, logical + branchUseLockSuffix} {
				testutil.FailErr(t, "create logical lock", os.WriteFile(name, nil, 0o600))
				locks[name], err = os.Lstat(name)
				testutil.FailErr(t, "identify logical lock", err)
			}
			if variant == "mirror" {
				release, err := AcquireBranchUse(ctx, state, logical)
				testutil.FailErr(t, "hold logical lease", err)
				err = forgetPlacedBranch(ctx, state, physical)
				release()
				if !errors.Is(err, ErrBranchInUse) {
					t.Fatalf("forgot while leased: %v", err)
				}
				lock, err := acquireWorkspaceProvisionLock(ctx, state, logical)
				testutil.FailErr(t, "hold logical preparation", err)
				err = forgetPlacedBranch(ctx, state, physical)
				lock.close()
				if !errors.Is(err, ErrBranchInUse) {
					t.Fatalf("forgot while preparing: %v", err)
				}
				for name, before := range locks {
					after, err := os.Lstat(name)
					if err != nil || !os.SameFile(before, after) {
						t.Fatalf("lost busy lock %s: %v", name, err)
					}
				}
				if _, err := os.Stat(record); err != nil {
					t.Fatalf("removed busy mirror: %v", err)
				}
			}
			testutil.FailErr(t, "forget physical branch", forgetPlacedBranch(ctx, state, physical))
			for name, before := range locks {
				after, err := os.Lstat(name)
				if variant == "mirror" {
					if !os.IsNotExist(err) {
						t.Errorf("cleared mirror left lock %s: %v", name, err)
					}
				} else if err != nil || !os.SameFile(before, after) {
					t.Errorf("retained mirror lost lock %s: %v", name, err)
				}
			}
			if _, still, err := workerplacement.PhysicalBranchRoot(state, key, job); err != nil || still {
				t.Fatalf("placement remained=%v error=%v", still, err)
			}
			switch variant {
			case "mirror":
				if _, err := os.Stat(metaDir); !os.IsNotExist(err) {
					t.Fatalf("empty mirror directory: %v", err)
				}
			case "attached", "detached", "other project", "other view", "completed", "completed attached":
				_, statErr := os.Lstat(record)
				testutil.FailErr(t, "keep record beside unknown contents", statErr)
				m := NewManager(branches, HostSelector(), Filesystem{})
				_, err := m.RecoverWorkerViews(ctx)
				testutil.FailErr(t, "restart before sweep", err)
				none := func(context.Context) (map[string]struct{}, error) { return nil, nil }
				if variant == "attached" || variant == "completed attached" {
					_, err = ReconcileStaleSandboxes(ctx, branches, project, m.PrepareFolderRelease, testutil.AllBut(none))
				} else {
					_, err = ReconcileSandboxRoots(ctx, branches, nil, m.PrepareFolderRelease, testutil.AllBut(none))
				}
				got, readErr := os.ReadFile(filepath.Join(metaDir, "saved"))
				if err != nil || readErr != nil || string(got) != "work" {
					t.Fatalf("sweep=%v data=%q read=%v", err, got, readErr)
				}
				_, statErr = os.Lstat(record)
				testutil.FailErr(t, "keep record through sweep", statErr)
				b, err := m.CreateWorkerWorkspace(ctx, project, "new-job")
				testutil.FailErr(t, "start unrelated worker", err)
				testutil.FailErr(t, "release unrelated worker", m.DestroyWorkerWorkspace(ctx, b))
			default:
				_, err := os.Lstat(record)
				testutil.FailErr(t, "retain unverified record", err)
			}
		})
	}
}

func checkLastPlacement(t *testing.T, variant, state, branches, project, root, saved string) {
	t.Helper()
	ctx := t.Context()
	m := NewManager(branches, HostSelector(), Filesystem{})
	job := filepath.Base(root)
	key := enginepaths.ProjectKey(project)
	check := func() {
		t.Helper()
		got, err := os.ReadFile(saved)
		if err != nil || string(got) != "work" {
			t.Fatalf("last worker: data=%q read=%v", got, err)
		}
		if path, placed, err := workerplacement.PhysicalBranchRoot(state, key, job); err != nil || !placed || path != root {
			t.Fatalf("lost placement: %q placed=%v error=%v", path, placed, err)
		}
		_, err = os.Lstat(jobMetaPath(enginepaths.MetaDirForBranchRoot(root)))
		testutil.FailErr(t, "keep the physical record", err)
	}
	none := func(context.Context) (map[string]struct{}, error) { return nil, nil }
	sweep := func() (int, error) {
		if variant == "physical detached" {
			return ReconcileSandboxRoots(ctx, branches, nil, m.PrepareFolderRelease, testutil.AllBut(none))
		}
		return ReconcileStaleSandboxes(ctx, branches, project, m.PrepareFolderRelease, testutil.AllBut(none))
	}
	if variant == "physical direct" {
		testutil.FailErr(t, "end placed worker", m.DestroyWorkerWorkspace(ctx, &Binding{ID: job, Root: root}))
	} else if count, err := sweep(); count != 1 || err != nil {
		t.Fatalf("first sweep removed=%d error=%v", count, err)
	}
	check()
	testutil.FailErr(t, "release after failed creation", forgetPlacedBranch(ctx, state, root))
	check()
	m = NewManager(branches, HostSelector(), Filesystem{})
	_, err := m.RecoverWorkerViews(ctx)
	testutil.FailErr(t, "restart with retained metadata", err)
	if count, err := sweep(); count != 0 || err != nil {
		t.Fatalf("repeat sweep removed=%d error=%v", count, err)
	}
	check()
	b, err := m.CreateWorkerWorkspace(ctx, project, "unrelated")
	testutil.FailErr(t, "prepare another worker", err)
	testutil.FailErr(t, "end another worker", m.DestroyWorkerWorkspace(ctx, b))
	check()
	testutil.FailErr(t, "resolve extra file", os.Remove(saved))
	_, err = sweep()
	testutil.FailErr(t, "final sweep", err)
	if _, placed, err := workerplacement.PhysicalBranchRoot(state, key, job); err != nil || placed {
		t.Fatalf("placement remained=%v error=%v", placed, err)
	}
	if _, err := os.Lstat(enginepaths.WorkerPlacementFolderOf(root)); !os.IsNotExist(err) {
		t.Fatalf("placement folder after last worker: %v", err)
	}
}

func TestBranchRemovalRefusesReplacedLock(t *testing.T) {
	for _, suffix := range []string{branchUseLockSuffix, provisionLockSuffix} {
		t.Run(suffix, func(t *testing.T) {
			dir := t.TempDir()
			root := filepath.Join(dir, "worker")
			project, err := os.OpenRoot(dir)
			testutil.FailErr(t, "open project", err)
			defer func() { _ = project.Close() }()
			locks, err := tryBranchRemoval(project, root)
			testutil.FailErr(t, "hold both locks", err)
			defer locks.close()
			testutil.FailErr(t, "retire old lock", os.Rename(root+suffix, root+".old"))
			testutil.FailErr(t, "replace lock", os.WriteFile(root+suffix, []byte("new"), 0o600))
			if err := locks.removeHeldLocks(); !errors.Is(err, ErrBranchInUse) {
				t.Fatalf("withdraw replaced lock: %v", err)
			}
			data, err := os.ReadFile(root + suffix)
			if err != nil || string(data) != "new" {
				t.Fatalf("replacement data=%q err=%v", data, err)
			}
			if _, err := os.Stat(root + branchUseLockSuffix); err != nil {
				t.Fatalf("lease missing: %v", err)
			}
		})
	}
}

func TestSweepResumesWithdrawalAfterTheLastRecord(t *testing.T) {
	for _, scope := range []string{"attached", "detached"} {
		for _, point := range []string{"local use", "local provision", "placed use", "placed provision", "registration"} {
			t.Run(scope+"/"+point, func(t *testing.T) {
				ctx, state, project := t.Context(), t.TempDir(), t.TempDir()
				branches := enginepaths.WorkerBranchesRootUnder(state)
				key, job := enginepaths.ProjectKey(project), "interrupted"
				logical := filepath.Join(branches, key, job)
				root := logical
				placed := !strings.HasPrefix(point, "local")
				if placed {
					root = registerTestPlacement(t, state, key, job)
					layout := SandboxLayout{Roots: []projectroot.RootRef{{ID: "primary", Label: "repo", Path: project, IsPrimary: true}}}
					testutil.FailErr(t, "keep logical record", WriteJobMeta(enginepaths.MetaDirForBranchRoot(logical), jobMetaFromLayout(layout)))
				}
				testutil.FailErr(t, "create project", os.MkdirAll(filepath.Dir(root), 0o700))
				if point != "registration" {
					testutil.FailErr(t, "provision lock", os.WriteFile(root+provisionLockSuffix, nil, 0o600))
					if strings.HasSuffix(point, "use") {
						testutil.FailErr(t, "use lock", os.WriteFile(root+branchUseLockSuffix, nil, 0o600))
					}
				}
				m := NewManager(branches, HostSelector(), Filesystem{})
				defer m.CloseRecovery()
				retained := map[string]struct{}{job: {}}
				read := func(context.Context) (map[string]struct{}, error) { return retained, nil }
				sweep := func() {
					t.Helper()
					var err error
					if scope == "attached" {
						_, err = ReconcileStaleSandboxes(ctx, branches, project, m.PrepareFolderRelease, testutil.AllBut(read))
					} else {
						_, err = ReconcileSandboxRoots(ctx, branches, nil, m.PrepareFolderRelease, testutil.AllBut(read))
					}
					testutil.FailErr(t, "sweep", err)
				}
				sweep()
				retained = nil
				if point == "registration" {
					volume := enginepaths.WorkerPlacementFolderOf(root)
					marker := filepath.Join(volume, "placement.json")
					testutil.FailErr(t, "unplug", os.Rename(volume, volume+".away"))
					sweep()
					testutil.FailErr(t, "other disk", os.MkdirAll(filepath.Dir(root), 0o700))
					testutil.FailErr(t, "different marker", os.WriteFile(marker, []byte(`{"format_version":1,"id":"elsewhere"}`), 0o600))
					sweep()
					if _, found, err := workerplacement.BranchFolder(state, root); err != nil || !found {
						t.Fatalf("lost offline registration: found=%v err=%v", found, err)
					}
					testutil.FailErr(t, "set aside other disk", os.Rename(volume, volume+".other"))
					testutil.FailErr(t, "return disk", os.Rename(volume+".away", volume))
					testutil.FailErr(t, "deny project listing", os.Chmod(filepath.Dir(root), 0))
					if os.Geteuid() != 0 {
						var sweepErr error
						if scope == "attached" {
							_, sweepErr = ReconcileStaleSandboxes(ctx, branches, project, m.PrepareFolderRelease, testutil.AllBut(read))
						} else {
							_, sweepErr = ReconcileSandboxRoots(ctx, branches, nil, m.PrepareFolderRelease, testutil.AllBut(read))
						}
						if !errors.Is(sweepErr, os.ErrPermission) {
							t.Errorf("unreadable project answered: %v", sweepErr)
						}
					}
					testutil.FailErr(t, "restore project access", os.Chmod(filepath.Dir(root), 0o700))
					prep, err := acquireWorkspaceProvisionLock(ctx, state, logical)
					testutil.FailErr(t, "prepare worker", err)
					sweep()
					prep.close()
					if _, found, err := workerplacement.BranchFolder(state, root); err != nil || !found {
						t.Fatalf("lost reservation before publication: found=%v err=%v", found, err)
					}
				}
				release, err := AcquireBranchUse(ctx, state, logical)
				testutil.FailErr(t, "hold logical lease", err)
				sweep()
				release()
				if placed {
					if _, found, err := workerplacement.BranchFolder(state, root); err != nil || !found {
						t.Fatalf("lost busy registration: found=%v err=%v", found, err)
					}
				}
				sweep()
				if _, found, err := workerplacement.BranchFolder(state, root); err != nil || found {
					t.Fatalf("unfinished placement: found=%v err=%v", found, err)
				}
				for _, path := range []string{root + provisionLockSuffix, root + branchUseLockSuffix, logical + provisionLockSuffix, logical + branchUseLockSuffix, enginepaths.MetaDirForBranchRoot(logical)} {
					if _, err := os.Lstat(path); !os.IsNotExist(err) {
						t.Fatalf("left %s: %v", path, err)
					}
				}
			})
		}
	}
}

func registerTestPlacement(t *testing.T, state, key, job string) string {
	t.Helper()
	folder := workerplacement.Folder{ID: "volume", Path: filepath.Join(t.TempDir(), enginepaths.WorkerPlacementDirName(os.Getuid(), state))}
	testutil.FailErr(t, "create placement", os.Mkdir(folder.Path, 0o700))
	testutil.FailErr(t, "mark placement", os.WriteFile(filepath.Join(folder.Path, "placement.json"), []byte(`{"format_version":1,"id":"volume"}`), 0o600))
	registry, err := workerplacement.Load(state)
	testutil.FailErr(t, "read registry", err)
	registry.Folders = []workerplacement.Folder{folder}
	registry.Branches[workerplacement.BranchKey(key, job)] = folder.ID
	raw, err := json.Marshal(registry)
	testutil.FailErr(t, "encode placement", err)
	testutil.FailErr(t, "register", os.WriteFile(filepath.Join(state, enginepaths.WorkerPlacementsFileName), raw, 0o600))
	return filepath.Join(folder.BranchesRoot(), key, job)
}

func TestRetainedChildKeepsItsParentsAfterRestore(t *testing.T) {
	ctx, state, project := t.Context(), t.TempDir(), materializedSource(t)
	branches := enginepaths.WorkerBranchesRootUnder(state)
	m := newMaterializedManager(t, branches, HostSelector(), nil)
	roots := []projectroot.RootRef{{ID: "a", Path: project, Label: "primary", IsPrimary: true}}
	base, _, err := m.CreateWorkerBranch(ctx, roots, "a", "base")
	testutil.FailErr(t, "create parent", err)
	parent, err := PublishBranchCheckpoint(ctx, state, base.Root)
	testutil.FailErr(t, "publish parent", err)
	child, _, err := m.CreateStackedWorkerBranch(ctx, roots, "a", "child", parent)
	testutil.FailErr(t, "create child", err)
	services, err := m.layered()
	testutil.FailErr(t, "open recovery", err)
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(child.Root))
	testutil.FailErr(t, "read child", err)
	if len(meta.ParentCheckpointIDs) == 0 || meta.ParentCheckpointIDs[0] != parent {
		t.Fatal("missing parent in child record")
	}
	check := func() {
		t.Helper()
		_, err := services.recovery.WorkerParents(ctx, "child", meta.ParentCheckpointIDs)
		testutil.FailErr(t, "open child parents", err)
	}
	check()
	root := registerTestPlacement(t, state, enginepaths.ProjectKey(project), "child")
	testutil.FailErr(t, "empty placement project", os.MkdirAll(filepath.Dir(root), 0o700))
	removed, err := ReconcileStaleSandboxes(ctx, branches, project, m.PrepareFolderRelease, testutil.AllBut(func(context.Context) (map[string]struct{}, error) {
		return map[string]struct{}{"base": {}, "child": {}}, nil
	}))
	testutil.FailErr(t, "reconcile", err)
	check()
	if removed != 0 {
		t.Fatalf("swept %d retained workers", removed)
	}
}
