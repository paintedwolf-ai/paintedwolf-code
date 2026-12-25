package workspace

import (
	"context"
	"path/filepath"
	"sync"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
)

// heldBranch is a folder that recovery at engine start could not settle: a program
// of an earlier engine may still use it, or a record of it cannot be read.
type heldBranch struct {
	mu      sync.Mutex
	recover func(context.Context) error
}

// heldBranches holds a folder for every job that would run in it, not only for the
// one that was running.
var heldBranches sync.Map // branch root -> *heldBranch

// RefuseHeldBranch reports why no job may run in a branch yet. Each call looks
// again, and recovers and frees the branch once nothing stands in the way.
func RefuseHeldBranch(ctx context.Context, branchRoot string) error {
	root := filepath.Clean(branchRoot)
	found, ok := heldBranches.Load(root)
	if !ok {
		return nil
	}
	held := found.(*heldBranch)
	held.mu.Lock()
	defer held.mu.Unlock()
	if current, ok := heldBranches.Load(root); !ok || current != found {
		return nil
	}
	if err := held.recover(ctx); err != nil {
		return err
	}
	heldBranches.Delete(root)
	return nil
}

// holdUnrecovered holds the branches that engine start could not recover. recoverHeld
// finishes one of them later.
func holdUnrecovered(trees []JobTree, reports []recovery.WorkerRuntimeReport, recoverHeld func(context.Context, string) error) {
	roots := make(map[enginepaths.BranchName]string, len(trees))
	for _, tree := range trees {
		roots[tree.Name] = filepath.Clean(tree.Root)
	}
	for _, report := range reports {
		root, ok := roots[report.Branch]
		if report.Deletable() || !ok {
			continue
		}
		heldBranches.Store(root, &heldBranch{recover: func(ctx context.Context) error { return recoverHeld(ctx, root) }})
	}
}

// recoverHeldBranch finishes for one branch what engine start could not.
func (m *Manager) recoverHeldBranch(ctx context.Context, root string) error {
	if m.ProgramsLeft(root) { //nolint:contextcheck // The shared private Git store opens once for the engine, not for this call.
		return ErrBranchInUse
	}
	// Whoever is still recorded has ended, so this only clears the record.
	if err := endBranchWriters(ctx, root); err != nil {
		return err
	}
	view, mounted, err := recordedViewForBranch(m.branchRoot, root)
	if err != nil {
		return err
	}
	if coord := m.recoveryCoordinator(); coord != nil { //nolint:contextcheck // The shared private Git store opens once for the engine, not for this call.
		if mounted {
			if err := coord.AdoptRecordedView(view); err != nil {
				return err
			}
		}
		report := coord.RecoverWorkerRuntime(ctx, string(enginepaths.BranchNameOf(root)))
		logWorkerRecovery(ctx, report)
		if !report.Deletable() {
			return &recovery.RuntimeBlockedError{Report: report}
		}
	}
	if mounted {
		return markBranchNeedsRebuild(root)
	}
	return m.offerMaterializedBranch(ctx, root)
}
