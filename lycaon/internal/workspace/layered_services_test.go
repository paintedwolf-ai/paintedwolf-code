package workspace_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/claim"
	"github.com/lycaon/lycaon/internal/layeredfs/consumer"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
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

type writeLossMount struct {
	*adaptertest.Mounted
	released string
}

func (a *writeLossMount) Release(ctx context.Context, viewID string) (adapter.ReleaseReceipt, error) {
	receipt, err := a.Mounted.Release(ctx, viewID)
	if err == nil && receipt.Settled {
		a.released = viewID
		receipt.Diagnostic = "root primary lost unstable writes: disk full"
		receipt.LostWrites = []string{receipt.Diagnostic}
	}
	return receipt, err
}

func TestDestroyReportsLostWritesWhileCompletingRelease(t *testing.T) {
	manager, selector := fixtureMountedManager(t, nil)
	mount := &writeLossMount{Mounted: selector.LinuxAdapter.(*adaptertest.Mounted)}
	selector.LinuxAdapter = mount
	binding, _, err := manager.CreateWorkerBranch(t.Context(), singleRoot(t), "primary", "job-lost-writes")
	testutil.FailErr(t, "create mounted branch", err)
	if binding.View == nil || !mount.IsViewActive(binding.View.ViewID) {
		t.Fatal("worker did not acquire a mounted view")
	}
	coord, err := manager.CheckpointCoordinator()
	testutil.FailErr(t, "load recovery coordinator", err)
	_, err = coord.LoadWorkerJournal(binding.ID)
	testutil.FailErr(t, "load live worker journal", err)
	references := 0
	binding.ReleaseReference = func(_ workspace.HeldFolder, proof *recovery.WorkingProof) (bool, error) {
		if proof == nil || proof.BackingDir() != binding.View.BackingDir {
			return false, errors.New("missing proof for the worker's backing storage")
		}
		references++
		return true, nil
	}
	err = manager.DestroyWorkerWorkspace(t.Context(), binding)
	if mount.released != binding.View.ViewID || mount.IsViewActive(binding.View.ViewID) || references != 1 {
		t.Fatalf("released view=%q references=%d destroy=%v", mount.released, references, err)
	}
	if _, live := consumer.LookupBranchEngine(binding.Root); live {
		t.Fatal("released view still has an engine")
	}
	for _, path := range []string{binding.Root, enginepaths.MetaDirForBranchRoot(binding.Root)} {
		if _, statErr := os.Stat(path); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("settled release retained %s: %v", path, statErr)
		}
	}
	if _, journalErr := coord.LoadWorkerJournal(binding.ID); !errors.Is(journalErr, fs.ErrNotExist) {
		t.Fatalf("settled worker journal: %v", journalErr)
	}
	claims, claimErr := coord.ListClaims()
	testutil.FailErr(t, "read remaining claims", claimErr)
	for _, retained := range claims {
		if retained.WorkerID == binding.ID {
			t.Fatalf("settled worker still held by %+v", retained)
		}
	}
	var blocked *workspace.SettlementError
	var loss *adapter.ReleaseWriteLossError
	if !errors.As(err, &loss) || loss.ViewID != binding.View.ViewID || loss.AdapterID != mount.ID() || len(loss.Details) != 1 ||
		errors.As(err, &blocked) || errors.Is(err, claim.ErrSettlementUnresolved) {
		t.Fatalf("destroy = %v, want a reported write loss after settlement", err)
	}
}

// Fixture evidence: the unmount step of the fixture adapter fails, not a kernel unmount.
func TestAStackedWorkerThatCouldNotBeCreatedKeepsItsParentsWhileItsViewStays(t *testing.T) {
	failing := false
	manager, _ := fixtureMountedManager(t, func(context.Context, string, string) error {
		if failing {
			return errors.New("still mounted")
		}
		return nil
	})
	roots := singleRoot(t)
	gittest.InitCommit(t, roots[0].Path, "initial")
	parent, _, err := manager.CreateWorkerBranch(t.Context(), roots, "primary", "job-parent")
	testutil.FailErr(t, "create parent", err)
	coord, err := manager.CheckpointCoordinator()
	testutil.FailErr(t, "recovery coordinator", err)
	publisher, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
		Core: parent.View.Core, Store: coord.CheckpointStore(), WorkerID: "job-parent", TaskID: "job-parent", ProjectID: "project", SourceGeneration: "1",
		SelectedRoots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: roots[0].Path, IsPrimary: true}},
	})
	testutil.FailErr(t, "publisher", err)
	// Git refuses this HEAD after the child's view is live.
	_, err = publisher.Publish(t.Context(), checkpoint.PublishRequest{
		CheckpointID: "cp-parent", PrivateGit: checkpoint.PrivateGitSnapshot{HeadRef: "refs/heads/invalid..branch"},
	})
	testutil.FailErr(t, "publish parent", err)
	holdsParents := func() bool {
		claims, err := coord.ListClaims()
		testutil.FailErr(t, "list claims", err)
		return slices.ContainsFunc(claims, func(claim recovery.RetentionClaim) bool {
			return claim.Kind == recovery.ClaimStackedChild && claim.WorkerID == "job-child"
		})
	}

	failing = true
	if _, _, err := manager.CreateStackedWorkerBranch(t.Context(), roots, "primary", "job-child", "cp-parent"); !errors.Is(err, claim.ErrSettlementUnresolved) {
		t.Fatalf("create child = %v, want unresolved settlement", err)
	}
	if !holdsParents() {
		t.Fatal("the parents of a view that is still mounted are no longer claimed")
	}

	failing = false
	testutil.FailErr(t, "discard the child", manager.DiscardUnboundBranch(t.Context(), roots, "primary", "job-child", func(context.Context) error { return nil }))
	if holdsParents() {
		t.Fatal("a discarded child still claims its parents")
	}
	if _, kept, err := coord.LoadMountIdentity("job-child", "job-child"); err != nil || kept {
		t.Fatalf("a released view kept its identity: kept=%t err=%v", kept, err)
	}
}

func TestDestroyRetainsWriteLossWhenForgetReleasedViewFails(t *testing.T) {
	manager, selector := fixtureMountedManager(t, nil)
	mount := &writeLossMount{Mounted: selector.LinuxAdapter.(*adaptertest.Mounted)}
	selector.LinuxAdapter = mount
	binding, _, err := manager.CreateWorkerBranch(t.Context(), singleRoot(t), "primary", "job-forget-retry")
	testutil.FailErr(t, "create mounted branch", err)
	if binding.View == nil || !mount.IsViewActive(binding.View.ViewID) {
		t.Fatal("worker did not acquire a mounted view")
	}
	references := 0
	binding.ReleaseReference = func(_ workspace.HeldFolder, proof *recovery.WorkingProof) (bool, error) {
		if proof == nil || proof.BackingDir() != binding.View.BackingDir {
			return false, errors.New("missing proof for the worker's backing storage")
		}
		references++
		return true, nil
	}

	// Obstruct ForgetReleasedView after the adapter releases the view with lost writes.
	branches := filepath.Dir(filepath.Dir(binding.Root))
	claimPath := filepath.Join(branches, ".adapter", "recovery", "retention", "claim-unsettled-"+binding.View.ViewID+".json")
	testutil.FailErr(t, "obstruct unsettled claim path", os.MkdirAll(claimPath, 0o755))

	err = manager.DestroyWorkerWorkspace(t.Context(), binding)
	var blocked *workspace.SettlementError
	var loss *adapter.ReleaseWriteLossError
	if !errors.As(err, &blocked) || !errors.As(err, &loss) || loss.ViewID != binding.View.ViewID || len(loss.Details) != 1 {
		t.Fatalf("first destroy = %v, want SettlementError joined with ReleaseWriteLossError", err)
	}
	if mount.released != binding.View.ViewID || mount.IsViewActive(binding.View.ViewID) || references != 0 {
		t.Fatalf("first destroy state: released=%q active=%v references=%d", mount.released, mount.IsViewActive(binding.View.ViewID), references)
	}
	if _, statErr := os.Stat(binding.Root); statErr != nil {
		t.Fatalf("branch folder should remain in custody after ForgetReleasedView failure: %v", statErr)
	}

	// Remove the obstruction and retry; the lost writes from the first attempt must still be reported.
	testutil.FailErr(t, "remove claim obstruction", os.Remove(claimPath))

	err = manager.DestroyWorkerWorkspace(t.Context(), binding)
	if references != 1 {
		t.Fatalf("retry references = %d, want 1 (err=%v)", references, err)
	}
	for _, path := range []string{binding.Root, enginepaths.MetaDirForBranchRoot(binding.Root)} {
		if _, statErr := os.Stat(path); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("retry retained %s: %v", path, statErr)
		}
	}
	loss = nil
	blocked = nil
	if !errors.As(err, &loss) || loss.ViewID != binding.View.ViewID || loss.AdapterID != mount.ID() || len(loss.Details) != 1 || errors.As(err, &blocked) {
		t.Fatalf("retry destroy = %v, want preserved ReleaseWriteLossError without SettlementError", err)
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
	// All cases use an empty folder: files without a preparation record are kept whatever the release says.
	t.Run("settled release removes branch", func(t *testing.T) {
		branches := t.TempDir()
		root := filepath.Join(branches, "project", "job-removed")
		testutil.FailErr(t, "mkdir branch", os.MkdirAll(root, 0o750))
		manager := workspace.NewManager(branches, platform.NewSelector(platform.Config{}), workspace.Filesystem{})
		adp := refusingAdapter{receipt: adapter.ReleaseReceipt{Settled: true}}
		binding := &workspace.Binding{ID: "job-removed", Root: root, Adapter: adp, View: &adapter.PreparedView{ViewID: "view-removed"}}

		testutil.FailErr(t, "destroy settled branch", manager.DestroyWorkerWorkspace(t.Context(), binding))
		if _, err := os.Stat(root); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("settled release left branch behind: %v", err)
		}
	})

	errStillHeld := errors.New("still held")
	for _, tc := range []struct {
		name    string
		adp     refusingAdapter
		wantErr error
		wantSub string
	}{
		{name: "release error", adp: refusingAdapter{err: errStillHeld}, wantErr: errStillHeld},
		{name: "unsettled", adp: refusingAdapter{receipt: adapter.ReleaseReceipt{Settled: false, ReasonCode: adapter.ReasonCleanupFailed}}, wantSub: string(adapter.ReasonCleanupFailed)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			branches := t.TempDir()
			root := filepath.Join(branches, "project", "job-kept")
			testutil.FailErr(t, "mkdir branch", os.MkdirAll(root, 0o750))
			manager := workspace.NewManager(branches, platform.NewSelector(platform.Config{}), workspace.Filesystem{})
			binding := &workspace.Binding{ID: "job-kept", Root: root, Adapter: tc.adp, View: &adapter.PreparedView{ViewID: "view-kept"}}

			err := manager.DestroyWorkerWorkspace(t.Context(), binding)
			if err == nil {
				t.Fatal("destroy ignored the failed release")
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("destroy err = %v, want %v", err, tc.wantErr)
			}
			if tc.wantSub != "" && !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("destroy err = %v, want substring %q", err, tc.wantSub)
			}
			if _, err := os.Stat(root); err != nil {
				t.Fatalf("failed release deleted the branch: %v", err)
			}
		})
	}
}

func TestDestroyTreatsAViewTheAdapterNoLongerHoldsAsReleased(t *testing.T) {
	branches := t.TempDir()
	root := filepath.Join(branches, "project", "job-gone")
	testutil.FailErr(t, "mkdir branch", os.MkdirAll(root, 0o750))
	binding := &workspace.Binding{Root: root, Adapter: refusingAdapter{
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
