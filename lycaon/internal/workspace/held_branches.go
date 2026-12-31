package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
)

// heldBranch is a folder that engine start could not settle: a program of an earlier
// engine may still use it, or a record of it cannot be read. It is held for every job
// that would run in it, not only for the one that was running.
type heldBranch struct {
	mu      sync.Mutex
	recover func(context.Context) error
	// failure is what the last recovery failed with, reported once and not every round.
	failure string
}

var heldBranches sync.Map // branch root -> *heldBranch

// BranchHeld reports whether a branch still waits for its recovery. It only looks.
func BranchHeld(branchRoot string) bool {
	_, held := heldBranches.Load(filepath.Clean(branchRoot))
	return held
}

// RecoverHeldBranches recovers and frees every held branch in which no program is
// left. The queue's maintenance calls it; nobody waits for it. It returns only
// failures that the round before did not have.
func RecoverHeldBranches(ctx context.Context) error {
	var errs []error
	heldBranches.Range(func(root, value any) bool {
		held := value.(*heldBranch)
		held.mu.Lock()
		defer held.mu.Unlock()
		err := held.recover(ctx)
		switch {
		case err == nil:
			heldBranches.CompareAndDelete(root, value)
		case !errors.Is(err, ErrBranchInUse) && err.Error() != held.failure:
			held.failure = err.Error()
			errs = append(errs, err)
		}
		return ctx.Err() == nil
	})
	return errors.Join(errs...)
}

// holdUnrecovered holds the branches that engine start could not recover. recoverHeld
// finishes one of them later.
func holdUnrecovered(trees []JobTree, reports []recovery.WorkerRuntimeReport, recoverHeld func(context.Context, string) error) {
	roots := make(map[string]string, len(trees))
	for _, tree := range trees {
		roots[tree.JobID] = filepath.Clean(tree.Root)
	}
	for _, report := range reports {
		root, ok := roots[report.WorkerID]
		if report.Deletable() || !ok || report.Reason == recovery.ReasonVolumeUnavailable {
			continue
		}
		heldBranches.Store(root, &heldBranch{recover: func(ctx context.Context) error { return recoverHeld(ctx, root) }})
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
	// A view that engine start found is recovered as any user of its folder would.
	if err := m.CheckFolder(ctx, root); err != nil {
		return err
	}
	jobID := BranchName(root)
	coord := m.recoveryCoordinator() //nolint:contextcheck // The shared private Git store opens once for the engine, not for this call.
	view, mounted, err := recordedViewForBranch(coord, m.stateRoot, jobID, root, adapter.LoadRecordedConnections)
	if err != nil {
		return err
	}
	if coord != nil {
		if mounted {
			if err := coord.AdoptRecordedView(view); err != nil {
				return err
			}
		}
		report := coord.RecoverWorkerRuntime(ctx, jobID)
		if !report.Deletable() {
			return &recovery.RuntimeBlockedError{Report: report}
		}
		logWorkerRecovery(ctx, report)
	}
	if mounted {
		return markBranchNeedsRebuild(m.stateRoot, root)
	}
	meta, err := ReadBranchMeta(m.stateRoot, root)
	if err != nil {
		return err
	}
	if meta.folderState() == folderMaterialized {
		m.offerMaterializedBranch(root, jobID, meta)
	}
	return nil
}
