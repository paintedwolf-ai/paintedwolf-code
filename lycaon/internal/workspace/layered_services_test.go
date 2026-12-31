package workspace_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/layeredfs/claim"
	"github.com/lycaon/lycaon/internal/layeredfs/consumer"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/workspace"
)

func fixtureMountedManager(t *testing.T, unmount func(context.Context, string, string) error) (*workspace.Manager, *adapter.Selector) {
	t.Helper()
	mounted := adaptertest.NewMounted(adaptertest.MountedConfig{
		AdapterID: adapter.AdapterFUSELinux,
		MountProbeFn: func(context.Context, string, string) (adapter.ReasonCode, string, error) {
			return adapter.ReasonNone, "", nil
		},
		UnmountViewFn: unmount,
	})
	selector := adapter.NewSelector("linux", mounted, nil, adapter.NewEagerCopyAdapter())
	selector.BudgetFor = adaptertest.ZeroBudget
	selector.RequireConfinement, selector.Confinement = true, fixtureConfinement{}
	branches := t.TempDir()
	privateGit, err := workspace.OpenPrivateGit(branches)
	testutil.FailErr(t, "open private Git", err)
	return workspace.NewManager(branches, selector, workspace.Filesystem{}).WithPrivateGit(privateGit), selector
}

func singleRoot(t *testing.T) []projectroot.RootRef {
	t.Helper()
	source := t.TempDir()
	testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(source, "main.go"), []byte("package main\n"), 0o644))
	return []projectroot.RootRef{{ID: "primary", Label: "primary", Path: source, IsPrimary: true}}
}

// Fixture evidence: settlement fails in the fixture adapter's unmount step, not a kernel unmount.
func TestFailedSettlementKeepsTheBranchAndItsMetadataInCustody(t *testing.T) {
	failing := true
	manager, selector := fixtureMountedManager(t, func(context.Context, string, string) error {
		if failing {
			return errors.New("still mounted")
		}
		return nil
	})
	roots := singleRoot(t)
	binding, _, err := manager.CreateWorkerBranch(t.Context(), roots, "primary", "job-custody")
	testutil.FailErr(t, "create workspace", err)

	err = manager.DestroyWorkerWorkspace(t.Context(), binding)
	if !errors.Is(err, claim.ErrSettlementUnresolved) {
		t.Fatalf("destroy = %v, want unresolved settlement", err)
	}
	if _, statErr := os.Stat(binding.Root); statErr != nil {
		t.Fatalf("failed settlement removed the branch root: %v", statErr)
	}
	if _, statErr := os.Stat(enginepaths.MetaDirForBranchRoot(binding.Root)); statErr != nil {
		t.Fatalf("failed settlement removed branch metadata: %v", statErr)
	}
	if _, live := consumer.LookupBranchEngine(binding.Root); !live {
		t.Fatal("a view still in custody lost its engine")
	}
	if _, live := adaptertest.LiveView(selector, binding.View.ViewID); !live {
		t.Fatal("a view still in custody lost its registered view")
	}

	relabeled := append([]projectroot.RootRef(nil), roots...)
	relabeled[0].Label = "renamed"
	if _, _, err := manager.CreateWorkerBranch(t.Context(), relabeled, "primary", "job-custody"); !errors.Is(err, claim.ErrSettlementUnresolved) {
		t.Fatalf("rebuild over a view in custody = %v, want unresolved settlement", err)
	}

	failing = false
	testutil.FailErr(t, "retry destroy", manager.DestroyWorkerWorkspace(t.Context(), binding))
	if _, statErr := os.Stat(binding.Root); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("settled destroy kept the branch root: %v", statErr)
	}
	if _, live := consumer.LookupBranchEngine(binding.Root); live {
		t.Fatal("settled destroy left the engine registered")
	}
}

func TestRebuildRefusesABranchHoldingALiveView(t *testing.T) {
	manager, selector := fixtureMountedManager(t, nil)
	roots := singleRoot(t)
	binding, _, err := manager.CreateWorkerBranch(t.Context(), roots, "primary", "job-live")
	testutil.FailErr(t, "create workspace", err)
	t.Cleanup(func() { _ = manager.DestroyWorkerWorkspace(t.Context(), binding) })

	// The same source and job name the same branch; a label change alone defeats the layout match.
	relabeled := append([]projectroot.RootRef(nil), roots...)
	relabeled[0].Label = "renamed"
	_, _, err = manager.CreateWorkerBranch(t.Context(), relabeled, "primary", "job-live")
	if !errors.Is(err, workspace.ErrBranchInUse) {
		t.Fatalf("rebuild over a live view = %v, want ErrBranchInUse", err)
	}
	if _, live := adaptertest.LiveView(selector, binding.View.ViewID); !live {
		t.Fatal("rebuild disturbed the live view")
	}
}

func TestMaterializedRootsAreManagedGitViewsForThePrimaryWorker(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve base", err)
	roots := make([]projectroot.RootRef, 0, 2)
	for _, id := range []string{"p", "s"} {
		dir := filepath.Join(base, id)
		testutil.FailErr(t, "mkdir root", os.MkdirAll(dir, 0o755))
		testutil.FailErr(t, "write root", os.WriteFile(filepath.Join(dir, "file.txt"), []byte(id+"\n"), 0o644))
		gittest.InitCommit(t, dir, "initial "+id)
		roots = append(roots, projectroot.RootRef{ID: id, Label: id, Path: dir, IsPrimary: id == "p"})
	}
	branches := t.TempDir()
	privateGit, err := workspace.OpenPrivateGit(branches)
	testutil.FailErr(t, "open private Git", err)
	manager := workspace.NewManager(branches, platform.NewSelector(platform.Config{}), workspace.Filesystem{}).WithPrivateGit(privateGit)
	binding, _, err := manager.CreateWorkerBranch(t.Context(), roots, "p", "job-roots")
	testutil.FailErr(t, "create workspace", err)
	t.Cleanup(func() { _ = manager.DestroyWorkerWorkspace(t.Context(), binding) })

	worktree, finish, managed, err := privategit.PrepareManagerViewOperation(t.Context(), privateGit, binding.Root, "job-roots")
	testutil.FailErr(t, "prepare from the branch", err)
	if !managed || filepath.Dir(worktree) != filepath.Clean(binding.Root) {
		t.Fatalf("branch does not address the primary view: managed=%v worktree=%s", managed, worktree)
	}
	testutil.FailErr(t, "finish", finish())
	if out := gittest.Run(t, worktree, "log", "--format=%s"); !strings.Contains(out, "initial p") {
		t.Fatalf("primary view history = %q", out)
	}
}

// refusingAdapter fails or leaves unsettled every release of a view a binding names.
type refusingAdapter struct {
	adapter.Adapter
	receipt adapter.ReleaseReceipt
	err     error
}

func (a refusingAdapter) ID() adapter.AdapterID { return adapter.AdapterEagerCopy }

func (a refusingAdapter) Release(context.Context, string) (adapter.ReleaseReceipt, error) {
	return a.receipt, a.err
}

func TestDestroyKeepsTheBranchWhenAViewDoesNotRelease(t *testing.T) {
	for name, adp := range map[string]refusingAdapter{
		"release error": {err: errors.New("still held")},
		"unsettled":     {receipt: adapter.ReleaseReceipt{Settled: false, ReasonCode: adapter.ReasonCleanupFailed}},
	} {
		t.Run(name, func(t *testing.T) {
			branches := t.TempDir()
			root := filepath.Join(branches, "project", "job-kept")
			testutil.FailErr(t, "mkdir branch", os.MkdirAll(root, 0o750))
			keep := filepath.Join(root, "result.txt")
			testutil.FailErr(t, "write result", os.WriteFile(keep, []byte("result\n"), 0o644))
			manager := workspace.NewManager(branches, platform.NewSelector(platform.Config{}), workspace.Filesystem{})
			binding := &workspace.Binding{ID: "job-kept", Root: root, Adapter: adp, View: &adapter.PreparedView{ViewID: "view-kept"}}

			if err := manager.DestroyWorkerWorkspace(t.Context(), binding); err == nil {
				t.Fatal("destroy ignored the failed release")
			}
			if _, err := os.Stat(keep); err != nil {
				t.Fatalf("failed release deleted the branch: %v", err)
			}
		})
	}
}

func TestDestroyTreatsAViewTheAdapterNoLongerHoldsAsReleased(t *testing.T) {
	branches := t.TempDir()
	root := filepath.Join(branches, "project", "job-gone")
	testutil.FailErr(t, "mkdir branch", os.MkdirAll(root, 0o750))
	binding := &workspace.Binding{ID: "job-gone", Root: root, Adapter: refusingAdapter{
		err: &adapter.AdapterError{AdapterID: adapter.AdapterEagerCopy, Op: "release", ReasonCode: adapter.ReasonViewNotFound},
	}, View: &adapter.PreparedView{ViewID: "view-gone"}}
	testutil.FailErr(t, "destroy", workspace.NewManager(branches, platform.NewSelector(platform.Config{}), workspace.Filesystem{}).DestroyWorkerWorkspace(t.Context(), binding))
	if _, err := os.Stat(root); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("branch remains: %v", err)
	}
}

func TestRoundStartSealingInheritedEditsPreservesLaneLineage(t *testing.T) {
	ctx := t.Context()
	stateRoot := t.TempDir()
	branches := enginepaths.WorkerBranchesRootUnder(stateRoot)
	privateGit, err := workspace.OpenPrivateGit(branches)
	testutil.FailErr(t, "open private Git", err)
	manager := workspace.NewManager(branches, platform.NewSelector(platform.Config{}), workspace.Filesystem{}).WithPrivateGit(privateGit)
	roots := singleRoot(t)
	binding, _, err := manager.CreateWorkerBranch(ctx, roots, "primary", "lane-seal")
	testutil.FailErr(t, "create workspace", err)
	t.Cleanup(func() { _ = manager.DestroyWorkerWorkspace(ctx, binding) })

	// Round 1 edits and publishes a settled checkpoint.
	testutil.FailErr(t, "write round 1", os.WriteFile(filepath.Join(binding.Root, "r1.txt"), []byte("round-1\n"), 0o644))
	settled := map[string]bool{}
	isSettled := func(id string) bool { return settled[id] }
	cp1, err := workspace.PublishBranchCheckpoint(ctx, stateRoot, binding.Root, isSettled)
	testutil.FailErr(t, "publish round 1", err)
	if cp1 == "" {
		t.Fatal("round 1 checkpoint is empty")
	}
	settled[cp1] = true

	// Surviving edit before round 2 binds is sealed by RoundStart; it is not a settled result.
	testutil.FailErr(t, "write surviving edit", os.WriteFile(filepath.Join(binding.Root, "surviving.txt"), []byte("between rounds\n"), 0o644))
	sealID, err := workspace.RoundStart(ctx, stateRoot, binding.Root)
	testutil.FailErr(t, "RoundStart seal", err)
	if sealID == "" || sealID == cp1 {
		t.Fatalf("RoundStart = %q, want distinct seal checkpoint (cp1=%q)", sealID, cp1)
	}

	// BranchStartsFrom must walk through the unsettled seal checkpoint back to settled cp1.
	starts, err := workspace.BranchStartsFrom(binding.Root, isSettled)
	testutil.FailErr(t, "BranchStartsFrom after seal", err)
	if len(starts) != 1 || starts[0] != cp1 {
		t.Fatalf("BranchStartsFrom = %v, want [%s]", starts, cp1)
	}

	// Round 2 edits and publishes; its parent chain must reach cp1.
	testutil.FailErr(t, "write round 2", os.WriteFile(filepath.Join(binding.Root, "r2.txt"), []byte("round-2\n"), 0o644))
	cp2, err := workspace.PublishBranchCheckpoint(ctx, stateRoot, binding.Root, isSettled)
	testutil.FailErr(t, "publish round 2", err)
	if cp2 == "" || cp2 == cp1 || cp2 == sealID {
		t.Fatalf("round 2 checkpoint = %q (cp1=%q seal=%q)", cp2, cp1, sealID)
	}
	meta, err := workspace.LoadJobMeta(enginepaths.MetaDirForBranchRoot(binding.Root))
	testutil.FailErr(t, "load job meta", err)
	_, manifest, err := meta.OpenPublication(stateRoot, cp2)
	testutil.FailErr(t, "open round 2 manifest", err)
	if len(manifest.ParentCheckpoints) != 1 || manifest.ParentCheckpoints[0] != cp1 {
		t.Fatalf("round 2 ParentCheckpoints = %v, want [%s]", manifest.ParentCheckpoints, cp1)
	}
}
