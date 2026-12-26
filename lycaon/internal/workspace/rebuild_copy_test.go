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
			cp, err := PublishBranchCheckpoint(ctx, mgr.stateRoot, b.Root)
			testutil.FailErr(t, "publish", err)
			parent := ""
			if n == 2 {
				parent = cp
				b, _, err = mgr.CreateStackedWorkerBranch(ctx, roots, "a", "recover-child", parent)
				testutil.FailErr(t, "stack on published copy", err)
				testutil.FailErr(t, "edit child", os.WriteFile(filepath.Join(b.Root, dir, "child.go"), []byte("package child\n"), 0o644))
				cp, err = PublishBranchCheckpoint(ctx, mgr.stateRoot, b.Root)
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
				lock, err := acquireWorkspaceProvisionLock(ctx, mgr.stateRoot, b.Root)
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
			root := filepath.Join(mgr.branchRoot, "project", "job")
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
			if !retried || err != nil || !BranchTreePresent(root) {
				t.Fatalf("copy retry=%v err=%v", retried, err)
			}
		})
	}
}
