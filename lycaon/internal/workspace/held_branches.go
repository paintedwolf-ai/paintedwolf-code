package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
)

// heldBranches are the folders that engine start could not settle, each with what
// recovers it: a program of an earlier engine may still use the folder, or a record
// of it cannot be read. A folder is held for every job that would run in it, not only
// for the one that was running.
var heldBranches sync.Map // branch root -> func(context.Context) error

// BranchHeld reports whether a branch still waits for its recovery. It only looks.
func BranchHeld(branchRoot string) bool {
	_, held := heldBranches.Load(filepath.Clean(branchRoot))
	return held
}

// RecoverHeldBranches recovers and frees every held branch in which no program is
// left. The queue's maintenance calls it, one round at a time; nobody waits for it.
func RecoverHeldBranches(ctx context.Context) error {
	var errs []error
	heldBranches.Range(func(root, recoverHeld any) bool {
		err := recoverHeld.(func(context.Context) error)(ctx)
		if err == nil {
			heldBranches.Delete(root)
		} else if !errors.Is(err, ErrBranchInUse) {
			errs = append(errs, err)
		}
		return ctx.Err() == nil
	})
	return errors.Join(errs...)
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
		heldBranches.Store(root, func(ctx context.Context) error { return recoverHeld(ctx, root) })
	}
}

// recoverHeldBranch finishes for one branch what engine start could not.
func (m *Manager) recoverHeldBranch(ctx context.Context, root string) error {
	if _, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) {
		return nil // it has gone with its job
	}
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
