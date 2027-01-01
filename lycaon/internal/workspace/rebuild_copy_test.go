package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testvolume"
)

func overBudgetManager(t *testing.T, branches string) (*Manager, *atomic.Int32) {
	t.Helper()
	var mounted atomic.Int32
	mount := adaptertest.NewMounted(adaptertest.MountedConfig{
		AdapterID: adapter.AdapterFUSELinux,
		MountProbeFn: func(context.Context, string, string) (adapter.ReasonCode, string, error) {
			return adapter.ReasonNone, "", nil
		},
		MountViewFn: func(context.Context, string, []adapter.PreparedRoot) error { mounted.Add(1); return nil },
	})
	selector := adapter.NewSelector("linux", mount, nil, adapter.NewEagerCopyAdapter())
	selector.RequireConfinement, selector.Confinement = true, passingConfinement{}
	// Clones cost nothing here, so the survey says under budget; then no clone succeeds.
	selector.BudgetFor = func(class adapter.BudgetClass) adapter.BudgetFact {
		return adapter.BudgetFact{Class: class, Limit: 30, EntryCost: 1}
	}
	mgr := newMaterializedManager(t, branches, selector, func(src, dst string) (bool, error) {
		if strings.HasPrefix(filepath.Base(filepath.Dir(dst)), ".clone-source-probe-") {
			return testvolume.CopyAsClone(src, dst)
		}
		return false, nil
	})
	return mgr, &mounted
}

func TestRecoveredCopyCanMoveToAMount(t *testing.T) {
	for _, n := range []int{1, 2} {
		t.Run([]string{"one", "two"}[n-1], func(t *testing.T) {
			ctx := t.Context()
			branches := t.TempDir()
			mgr := newMaterializedManager(t, branches, platform.NewSelector(platform.Config{}), nil)
			roots := []projectroot.RootRef{{ID: "a", Path: materializedSource(t), Label: "primary", IsPrimary: true}}
			dir := ""
			if n == 2 {
				roots = append(roots, projectroot.RootRef{ID: "b", Path: materializedSource(t), Label: "second"})
				var err error
				dir, err = projectroot.BranchDirForID("a")
				testutil.FailErr(t, "primary target", err)
			}
			b, _, err := mgr.CreateWorkerBranch(ctx, roots, "a", "recover-copy")
			testutil.FailErr(t, "prepare", err)
			testutil.FailErr(t, "edit", os.WriteFile(filepath.Join(b.Root, dir, "main.go"), []byte("package edited\n"), 0o644))
			cp, err := PublishBranchCheckpoint(ctx, mgr.placement.stateRoot, b.Root)
			testutil.FailErr(t, "publish", err)
			parent := ""
			if n == 2 {
				parent = cp
				b, _, err = mgr.CreateStackedWorkerBranch(ctx, roots, "a", "recover-child", parent)
				testutil.FailErr(t, "stack on published copy", err)
				testutil.FailErr(t, "edit child", os.WriteFile(filepath.Join(b.Root, dir, "child.go"), []byte("package child\n"), 0o644))
				cp, err = PublishBranchCheckpoint(ctx, mgr.placement.stateRoot, b.Root)
				testutil.FailErr(t, "publish child", err)
			}
			preparePreviouslyEvictedCopy(t, mgr, b.Root)
			if parent != "" {
				coord, _, err := mgr.recoveryCoordinatorForJob(b.ID)
				testutil.FailErr(t, "open recovery", err)
				stop := errors.New("interrupted restore")
				_, err = mgr.rebuildWorkerWorkspace(ctx, b.Root, adapter.PreparationMaterialized, coord, func(context.Context, SandboxLayout, string) error {
					return stop
				}, func(string) error {
					t.Fatal("completed interrupted recovery")
					return nil
				})
				if !errors.Is(err, stop) {
					t.Fatalf("interrupt reconstruction: %v", err)
				}
				meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(b.Root))
				if err != nil || meta.SnapshotComplete || len(meta.ParentCheckpointIDs) != 1 || meta.ParentCheckpointIDs[0] != parent {
					t.Fatalf("interrupted child lost preparation: %+v %v", meta, err)
				}
				// A failed replacement must leave the published branch rebuildable.
				lock, err := acquireWorkspaceProvisionLock(ctx, mgr.placement.stateRoot, b.Root)
				testutil.FailErr(t, "lock evicted branch", err)
				before, err := readProjectMeta(lock.project, b.ID)
				testutil.FailErr(t, "read evicted record", err)
				rejected := before
				rejected.FormatVersion = -1
				_, err = mgr.createBranchSkeleton(ctx, lock.project, b.Root, rejected, rebuildWorker)
				lock.close()
				if err == nil {
					t.Fatal("wrote unsupported record")
				}
				after, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(b.Root))
				if err != nil || !reflect.DeepEqual(before, after) {
					t.Fatalf("replacement lost recovery record: before=%+v after=%+v err=%v", before, after, err)
				}
			}
			reopened, mounts := overBudgetManager(t, branches)
			built, err := reopened.RebuildRecoveredBranch(ctx, b.Root)
			testutil.FailErr(t, "reconstruct", err)
			meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(b.Root))
			if err != nil || !built || mounts.Load() != 1 || meta.folderState() != folderMounted || meta.LastPublishedCheckpointID != cp {
				t.Fatalf("rebuild=%v mounts=%d checkpoint=%s meta=%+v err=%v", built, mounts.Load(), cp, meta, err)
			}
			if parent != "" && (len(meta.ParentCheckpointIDs) != 1 || meta.ParentCheckpointIDs[0] != parent) {
				t.Fatalf("recovered parents %q, want %s", meta.ParentCheckpointIDs, parent)
			}
			// The test mount serves nothing on disk, so read what the worker would see from the view.
			view, _, _, ok := LookupBranchPreparedView(b.Root)
			if !ok || view == nil || view.Core == nil {
				t.Fatal("recovered branch has no live view")
			}
			gotMain, err := view.Core.ReadFile(layeredfs.QualifiedPath{RootID: "a", Rel: "main.go"})
			testutil.FailErr(t, "read recovered main.go", err)
			if string(gotMain) != "package edited\n" {
				t.Fatalf("recovered main.go = %q, want %q", string(gotMain), "package edited\n")
			}
			if parent != "" {
				gotChild, err := view.Core.ReadFile(layeredfs.QualifiedPath{RootID: "a", Rel: "child.go"})
				testutil.FailErr(t, "read recovered child.go", err)
				if string(gotChild) != "package child\n" {
					t.Fatalf("recovered child.go = %q, want %q", string(gotChild), "package child\n")
				}
			}
			testutil.FailErr(t, "release", reopened.DestroyWorkerWorkspace(ctx, &Binding{ID: b.ID, Root: b.Root}))
		})
	}
}

func TestFailedRestoreReleasesOnlyItsOwnCopy(t *testing.T) {
	for _, failure := range []string{"read", "cancel", "connection", "replacement", "record"} {
		t.Run(failure, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			mgr := newMaterializedManager(t, t.TempDir(), platform.NewSelector(platform.Config{}), nil)
			root := filepath.Join(mgr.placement.branchRoot, "project", "job")
			dir := enginepaths.MetaDirForBranchRoot(root)
			meta := JobMeta{Roots: []JobMetaRoot{{ID: "a", Path: materializedSource(t), Label: "primary", IsPrimary: true}}, Settled: true}
			testutil.FailErr(t, "seed settled branch", WriteJobMeta(dir, meta))
			kind := adapter.PreparationMaterialized
			if failure == "connection" {
				kind = adapter.PreparationMounted
			}
			want := os.ErrNotExist
			_, err := mgr.rebuildWorkerWorkspace(ctx, root, kind, nil, func(ctx context.Context, _ SandboxLayout, target string) error {
				switch failure {
				case "record":
					return os.WriteFile(filepath.Join(target, "unserved"), []byte("copy"), 0o600)
				case "replacement":
					testutil.FailErr(t, "move copy", os.Rename(target, target+".old"))
					testutil.FailErr(t, "replace copy", os.Mkdir(target, 0o750))
				case "cancel":
					cancel()
					want = context.Canceled
					return ctx.Err()
				}
				_, err := os.ReadFile(filepath.Join(target, "absent"))
				return err
			}, func(string) error {
				if failure != "record" {
					t.Fatal("completed failed restore")
				}
				return want
			})
			if !errors.Is(err, want) {
				t.Fatalf("restore error=%v want %v", err, want)
			}
			retried := false
			_, err = mgr.RebuildWorkerWorkspace(t.Context(), root, func(context.Context, SandboxLayout, string) error {
				retried = true
				return nil
			})
			if failure == "replacement" || failure == "connection" {
				meta, readErr := LoadJobMeta(dir)
				if retried || err == nil || readErr != nil || meta.folderState() != folderUnfinished {
					t.Fatalf("unexpected retry=%v err=%v record=%+v read=%v", retried, err, meta, readErr)
				}
				return
			}
			if present, readErr := BranchTreePresent(root); readErr != nil || !retried || err != nil || !present {
				t.Fatalf("copy retry=%v err=%v", retried, err)
			}
		})
	}
}

func TestPublishedChildSurvivesInterruptedReconstruction(t *testing.T) {
	for _, point := range []string{"directory", "record", "first root", "second root", "restore", "finish", "foreign file", "second directory", "second foreign file"} {
		for _, stop := range []string{"restart", "error"} {
			t.Run(point+"/"+stop, func(t *testing.T) {
				ctx, branches := t.Context(), t.TempDir()
				open := func() *Manager {
					return newMaterializedManager(t, branches, platform.NewSelector(platform.Config{}), nil)
				}
				m := open()
				roots := []projectroot.RootRef{
					{ID: "a", Path: materializedSource(t), Label: "primary", IsPrimary: true},
					{ID: "b", Path: materializedSource(t), Label: "second"},
				}
				first, err := projectroot.BranchDirForID("a")
				testutil.FailErr(t, "primary name", err)
				second, err := projectroot.BranchDirForID("b")
				testutil.FailErr(t, "secondary name", err)
				base, _, err := m.CreateWorkerBranch(ctx, roots, "a", "base")
				testutil.FailErr(t, "create parent", err)
				testutil.FailErr(t, "edit parent", os.WriteFile(filepath.Join(base.Root, first, "main.go"), []byte("parent\n"), 0o644))
				parent, err := PublishBranchCheckpoint(ctx, m.placement.stateRoot, base.Root)
				testutil.FailErr(t, "publish parent", err)
				child, layout, err := m.CreateStackedWorkerBranch(ctx, roots, "a", "child", parent)
				testutil.FailErr(t, "create child", err)
				root := child.Root
				testutil.FailErr(t, "edit child", os.WriteFile(filepath.Join(root, second, "child.go"), []byte("child\n"), 0o644))
				cp, err := PublishBranchCheckpoint(ctx, m.placement.stateRoot, root)
				testutil.FailErr(t, "publish child", err)
				preparePreviouslyEvictedCopy(t, m, root)
				testutil.FailErr(t, "finish interrupted eviction", m.EvictWorkerBranch(ctx, root, nil))
				if point == "second directory" || point == "second foreign file" {
					interruptChildRebuild(t, m, child, layout, parent, "restore", "error")
					// Occupy any inode freed by the first withdrawal.
					testutil.FailErr(t, "another directory", os.Mkdir(root+".other", 0o700))
					interruptChildRebuild(t, m, child, layout, parent, strings.TrimPrefix(point, "second "), "restart")
					saved, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(root))
					testutil.FailErr(t, "read interrupted preparation", err)
					current, err := fspath.EntryIdentity(root)
					testutil.FailErr(t, "second directory", err)
					if saved.Preparing == "" || fspath.SameEntryAcrossRestart(saved.Preparing, current) {
						t.Fatalf("need distinct preparations: %q and %q", saved.Preparing, current)
					}
				} else {
					interruptChildRebuild(t, m, child, layout, parent, point, stop)
				}
				if stop == "restart" {
					m.CloseRecovery()
					m = open()
					_, err := m.RecoverWorkerViews(ctx)
					testutil.FailErr(t, "recover worker views", err)
				}
				defer m.CloseRecovery()
				built, err := m.RebuildRecoveredBranch(ctx, root)
				if strings.HasSuffix(point, "foreign file") {
					got, readErr := os.ReadFile(filepath.Join(root, "foreign"))
					if built || err == nil || readErr != nil || string(got) != "keep" {
						t.Fatalf("unexpected replacement built=%v err=%v file=%q read=%v", built, err, got, readErr)
					}
					return
				}
				if err != nil || !built {
					t.Fatalf("rebuild=%v err=%v", built, err)
				}
				meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(root))
				if err != nil || !reflect.DeepEqual(meta.ParentCheckpointIDs, []string{parent}) || meta.LastPublishedCheckpointID != cp {
					t.Fatalf("recovered child=%+v err=%v", meta, err)
				}
				for name, want := range map[string]string{filepath.Join(first, "main.go"): "parent\n", filepath.Join(second, "child.go"): "child\n"} {
					got, err := os.ReadFile(filepath.Join(root, name))
					if err != nil || string(got) != want {
						t.Fatalf("%s: got %q err=%v", name, got, err)
					}
				}
			})
		}
	}
}

// Leave the durable prefix a stopped process would leave, or run the
// corresponding rollback while the original provision lock is still held.
func interruptChildRebuild(t *testing.T, m *Manager, b *Binding, layout SandboxLayout, parent, point, stop string) {
	t.Helper()
	ctx := t.Context()
	if stop == "error" && (point == "restore" || point == "finish") {
		coord, _, err := m.recoveryCoordinatorForJob(b.ID)
		testutil.FailErr(t, "load child journal", err)
		interrupted := errors.New("interrupted reconstruction")
		_, err = m.rebuildWorkerWorkspace(ctx, b.Root, adapter.PreparationMaterialized, coord, func(_ context.Context, got SandboxLayout, root string) error {
			for _, source := range got.Roots {
				dir, err := projectroot.BranchDirForID(source.ID)
				testutil.FailErr(t, "restore root", err)
				testutil.FailErr(t, "restore content", os.WriteFile(filepath.Join(root, dir, "main.go"), []byte("partial"), 0o600))
				if point == "restore" {
					return interrupted
				}
			}
			return nil
		}, func(string) error {
			if point != "finish" {
				t.Fatal("finished an incomplete restore")
			}
			return interrupted
		})
		if !errors.Is(err, interrupted) {
			t.Fatalf("interrupted %s: %v", point, err)
		}
		return
	}
	lock, err := acquireWorkspaceProvisionLock(ctx, m.placement.stateRoot, b.Root)
	testutil.FailErr(t, "provision lock", err)
	defer lock.close()
	testutil.FailErr(t, "start replacement", os.Mkdir(b.Root, 0o750))
	id, err := fspath.EntryIdentity(b.Root)
	testutil.FailErr(t, "identify replacement", err)
	if point == "foreign file" {
		testutil.FailErr(t, "unowned file", os.WriteFile(filepath.Join(b.Root, "foreign"), []byte("keep"), 0o600))
	}
	if point == "directory" || point == "foreign file" {
		if stop == "error" {
			err := removeEmptySkeleton(m.placement.stateRoot, lock.project, verifiedTree{root: b.Root, identity: id}, nil, nil)
			if (err == nil) != (point == "directory") {
				t.Fatalf("empty rollback: %v", err)
			}
		}
		return
	}
	meta := jobMetaFromLayout(layout)
	meta.ParentCheckpointIDs, meta.Preparing = []string{parent}, id
	testutil.FailErr(t, "replace record", WriteJobMeta(enginepaths.MetaDirForBranchRoot(b.Root), meta))
	if point != "record" {
		for _, source := range layout.Roots {
			dir, err := projectroot.BranchDirForID(source.ID)
			testutil.FailErr(t, "root name", err)
			testutil.FailErr(t, "create root", os.Mkdir(filepath.Join(b.Root, dir), 0o750))
			if point == "first root" {
				break
			}
			if point == "restore" && source.IsPrimary || point == "finish" {
				testutil.FailErr(t, "partial restore", os.WriteFile(filepath.Join(b.Root, dir, "main.go"), []byte("partial\n"), 0o644))
			}
		}
	}
	if stop == "error" {
		binding := &Binding{ID: b.ID, StateRoot: m.placement.stateRoot, Root: b.Root, preparing: id}
		if point == "record" {
			dir, err := openBranchMeta(m.placement.stateRoot, b.Root)
			testutil.FailErr(t, "hold replaced record", err)
			defer func() { _ = dir.Close() }()
			testutil.FailErr(t, "settle after failed sync", binding.withdrawReplacement(ctx, lock.project, dir))
			return
		}
		testutil.FailErr(t, "discard unpublished reconstruction", binding.discardFailedCopy(ctx, m.placement.stateRoot, lock.project))
	}
}

func TestRejectedFirstRecordAllowsSameWorkerToStart(t *testing.T) {
	ctx, source := t.Context(), materializedSource(t)
	m := newMaterializedManager(t, t.TempDir(), platform.NewSelector(platform.Config{}), nil)
	defer m.CloseRecovery()
	root := m.jobRoot(source, "new")
	lock, err := acquireWorkspaceProvisionLock(ctx, m.placement.stateRoot, root)
	testutil.FailErr(t, "reserve new branch", err)
	meta := JobMeta{FormatVersion: -1, Roots: []JobMetaRoot{{ID: "a", Path: source, Label: "primary", IsPrimary: true}}}
	_, err = m.createBranchSkeleton(ctx, lock.project, root, meta, newWorker)
	lock.close()
	if err == nil {
		t.Fatal("accepted invalid first record")
	}
	b, err := m.CreateWorkerWorkspace(ctx, source, "new")
	testutil.FailErr(t, "retry same worker", err)
	if present, readErr := BranchTreePresent(root); readErr != nil || b.Root != root || !present {
		t.Fatalf("worker restarted at %s, want complete tree at %s", b.Root, root)
	}
	testutil.FailErr(t, "finish retried worker", m.DestroyWorkerWorkspace(ctx, b))
}

func TestFirstWriteCannotWithdrawAnotherMetadataDirectory(t *testing.T) {
	for _, replaced := range []bool{false, true} {
		state := t.TempDir()
		root := filepath.Join(state, "new")
		meta := enginepaths.MetaDirForBranchRoot(root)
		testutil.FailErr(t, "new tree", os.Mkdir(root, 0o750))
		testutil.FailErr(t, "new record folder", os.Mkdir(meta, 0o700))
		project, err := os.OpenRoot(state)
		testutil.FailErr(t, "open project", err)
		dir, err := project.OpenRoot(filepath.Base(meta))
		testutil.FailErr(t, "hold record folder", err)
		id, err := fspath.EntryIdentity(root)
		testutil.FailErr(t, "identify tree", err)
		if replaced {
			testutil.FailErr(t, "move record folder", os.Rename(meta, meta+".old"))
			testutil.FailErr(t, "replace record folder", os.Mkdir(meta, 0o700))
		} else {
			testutil.FailErr(t, "concurrent record", os.WriteFile(jobMetaPath(meta), []byte("keep"), 0o600))
		}
		before, err := os.Lstat(meta)
		testutil.FailErr(t, "record identity", err)
		err = removeEmptySkeleton(state, project, verifiedTree{root: root, identity: id}, nil, dir)
		_ = dir.Close()
		_ = project.Close()
		after, statErr := os.Lstat(meta)
		if err == nil || statErr != nil || !os.SameFile(before, after) {
			t.Fatalf("replaced=%v rollback=%v stat=%v", replaced, err, statErr)
		}
		if !replaced {
			data, readErr := os.ReadFile(jobMetaPath(meta))
			if readErr != nil || string(data) != "keep" {
				t.Fatalf("concurrent record=%q err=%v", data, readErr)
			}
		}
	}
}

func TestCommittedFirstRecordKeepsItsTreeForUnboundRecovery(t *testing.T) {
	ctx, source := t.Context(), materializedSource(t)
	m := newMaterializedManager(t, t.TempDir(), platform.NewSelector(platform.Config{}), nil)
	defer m.CloseRecovery()
	root := m.jobRoot(source, "unbound")
	lock, err := acquireWorkspaceProvisionLock(ctx, m.placement.stateRoot, root)
	testutil.FailErr(t, "reserve", err)
	testutil.FailErr(t, "create tree", os.Mkdir(root, 0o750))
	id, err := fspath.EntryIdentity(root)
	testutil.FailErr(t, "identify preparation", err)
	metaDir := enginepaths.MetaDirForBranchRoot(root)
	testutil.FailErr(t, "create record folder", os.Mkdir(metaDir, 0o700))
	dir, err := lock.project.OpenRoot(filepath.Base(metaDir))
	testutil.FailErr(t, "hold first record", err)
	roots := []projectroot.RootRef{{ID: projectroot.SingleRootID, Path: source, Label: "source", IsPrimary: true}}
	meta := jobMetaFromLayout(SandboxLayout{Roots: roots})
	meta.Preparing = id
	testutil.FailErr(t, "commit first record", writeHeldMeta(dir, meta, firstRecord))
	// A failed sync after rename enters cleanup with the record visible.
	if err := removeEmptySkeleton(m.placement.stateRoot, lock.project, verifiedTree{root: root, identity: id}, nil, dir); !errors.Is(err, ErrBranchRetained) {
		t.Fatalf("withdrew a committed preparation: %v", err)
	}
	meta.Preparing = "replacement"
	if err := writeHeldMeta(dir, meta, firstRecord); err == nil {
		t.Fatal("first publication overwrote an existing record")
	}
	_ = dir.Close()
	lock.close()
	if err := m.DiscardUnboundBranch(ctx, roots, projectroot.SingleRootID, "unbound", func(context.Context) error { return nil }); err != nil {
		t.Fatalf("discard interrupted worker: %v", err)
	}
	b, err := m.CreateWorkerWorkspace(ctx, source, "unbound")
	testutil.FailErr(t, "reuse job", err)
	testutil.FailErr(t, "release", m.DestroyWorkerWorkspace(ctx, b))
}
