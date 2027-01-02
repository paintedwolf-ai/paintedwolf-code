package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/testutil"
)

type mixedReleaseMount struct {
	*adaptertest.Mounted
	busy      error
	lossCalls int
}

func (a *mixedReleaseMount) Release(ctx context.Context, viewID string) (adapter.ReleaseReceipt, error) {
	if viewID == "busy" && a.busy != nil {
		return adapter.ReleaseReceipt{ViewID: viewID, ReasonCode: adapter.ReasonCleanupFailed}, a.busy
	}
	receipt, err := a.Mounted.Release(ctx, viewID)
	if viewID == "loss" {
		a.lossCalls++
		receipt.Diagnostic = "root primary lost unstable writes: disk full"
		receipt.LostWrites = []string{receipt.Diagnostic}
	}
	return receipt, err
}

func TestDestroyRetainsWriteLossAcrossSiblingReleaseFailure(t *testing.T) {
	stateRoot := t.TempDir()
	mgr := &Manager{placement: branchPlacement{stateRoot: stateRoot, branchRoot: enginepaths.WorkerBranchesRootUnder(stateRoot)}}
	root := filepath.Join(mgr.placement.branchRoot, "proj-a", "job-mixed")
	paths := []string{root, enginepaths.MetaDirForBranchRoot(root)}
	for _, path := range paths {
		testutil.FailErr(t, "create branch", os.MkdirAll(path, 0o750))
	}
	busy := errors.New("view in use")
	mount := &mixedReleaseMount{Mounted: adaptertest.NewMounted(adaptertest.MountedConfig{AdapterID: adapter.AdapterFUSELinux}), busy: busy}
	var views []*adapter.PreparedView
	for _, id := range []string{"loss", "busy"} {
		view, err := mount.Prepare(t.Context(), adapter.PrepareRequest{
			ViewID: id, RuntimeDir: t.TempDir(),
			Grants: []adapter.RootGrant{{RootID: "primary", Label: "primary", SourcePath: t.TempDir(), IsPrimary: true}},
		})
		testutil.FailErr(t, "prepare mounted view", err)
		views = append(views, view)
	}
	mgr.recordBranchViews(root, WorkspaceStrategySelection{Adapter: mount, AdapterID: mount.ID(), Facts: mount.Facts()}, views...)
	references := 0
	binding := &Binding{Root: root, Adapter: mount, View: views[0], ReleaseReference: func(_ HeldFolder, proof *recovery.WorkingProof) (bool, error) {
		if proof == nil {
			return false, errors.New("no storage proof")
		}
		references++
		return true, nil
	}}
	err := mgr.DestroyWorkerWorkspace(t.Context(), binding)
	var blocked *SettlementError
	var loss *adapter.ReleaseWriteLossError
	if !errors.As(err, &loss) || loss.ViewID != "loss" || len(loss.Details) != 1 ||
		!errors.Is(err, busy) || !errors.As(err, &blocked) || references != 0 || mount.IsViewActive("loss") || !mount.IsViewActive("busy") {
		t.Fatalf("failed sibling release: references=%d err=%v", references, err)
	}
	for _, path := range paths {
		_, statErr := os.Stat(path)
		testutil.FailErr(t, "retain branch in custody", statErr)
	}

	mount.busy = nil
	err = mgr.DestroyWorkerWorkspace(t.Context(), binding)
	if references != 1 || mount.IsViewActive("busy") || mount.lossCalls != 1 {
		t.Fatalf("retry: references=%d loss releases=%d err=%v", references, mount.lossCalls, err)
	}
	for _, path := range paths {
		if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("retry kept %s: %v", path, statErr)
		}
	}
	if !errors.As(err, &loss) || loss.ViewID != "loss" || len(loss.Details) != 1 || errors.Is(err, busy) || errors.As(err, &blocked) {
		t.Fatalf("retry = %v, want the settled sibling's write loss", err)
	}
}
