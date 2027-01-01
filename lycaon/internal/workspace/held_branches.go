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
	recover func(context.Context) (heldStop, error)
	// reported is where the last failure that was returned stopped.
	reported heldStop
}

// heldStop is where the recovery of a held branch stopped.
type heldStop struct {
	step heldStep
	// reason is why the runtime could not be settled.
	reason recovery.RecoveryReason
}

type heldStep string

const (
	heldAtPrograms   heldStep = "programs"
	heldAtWriters    heldStep = "writers"
	heldAtCheck      heldStep = "check"
	heldAtRecord     heldStep = "record"
	heldAtAdoption   heldStep = "adoption"
	heldAtRuntime    heldStep = "runtime"
	heldAtRebuild    heldStep = "rebuild"
	heldAtBranchMeta heldStep = "branch_meta"
)

var heldBranches sync.Map // branch root -> *heldBranch

// BranchHeld reports whether a branch still waits for its recovery. It only looks.
func BranchHeld(branchRoot string) bool {
	_, held := heldBranches.Load(filepath.Clean(branchRoot))
	return held
}

// RecoverHeldBranches recovers and frees every held branch in which no program is
// left. The queue's maintenance calls it; nobody waits for it. It returns the
// failure of a branch again only when the recovery stopped somewhere else.
func RecoverHeldBranches(ctx context.Context) error {
	var errs []error
	heldBranches.Range(func(root, value any) bool {
		held := value.(*heldBranch)
		held.mu.Lock()
		defer held.mu.Unlock()
		stop, err := held.recover(ctx)
		switch {
		case err == nil:
			heldBranches.CompareAndDelete(root, value)
		case ctx.Err() == nil && !errors.Is(err, ErrBranchInUse) && stop != held.reported:
			held.reported = stop
			errs = append(errs, err)
		}
		return ctx.Err() == nil
	})
	return errors.Join(errs...)
}

// holdUnrecovered holds the branches that engine start could not recover. recoverHeld
// finishes one of them later.
func holdUnrecovered(trees []JobTree, reports []recovery.WorkerRuntimeReport, recoverHeld func(context.Context, string) (heldStop, error)) {
	roots := make(map[string]string, len(trees))
	for _, tree := range trees {
		roots[tree.JobID] = filepath.Clean(tree.Root)
	}
	for _, report := range reports {
		root, ok := roots[report.WorkerID]
		if report.Deletable() || !ok || report.Reason == recovery.ReasonVolumeUnavailable {
			continue
		}
		heldBranches.Store(root, &heldBranch{recover: func(ctx context.Context) (heldStop, error) { return recoverHeld(ctx, root) }})
	}
}

// recoverHeldBranch finishes for one branch what engine start could not.
func (m *Manager) recoverHeldBranch(ctx context.Context, root string) (heldStop, error) {
	stopped := func(step heldStep, err error) (heldStop, error) { return heldStop{step: step}, err }
	if _, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) {
		return heldStop{}, nil // it has gone with its job
	}
	if m.ProgramsLeft(root) { //nolint:contextcheck // The shared private Git store opens once for the engine, not for this call.
		return stopped(heldAtPrograms, ErrBranchInUse)
	}
	// Whoever is still recorded has ended, so this only clears the record.
	if err := endBranchWriters(ctx, root); err != nil {
		return stopped(heldAtWriters, err)
	}
	// A view that engine start found is recovered as any user of its folder would.
	if err := m.CheckFolder(ctx, root); err != nil {
		return stopped(heldAtCheck, err)
	}
	jobID := BranchName(root)
	coord := m.recoveryCoordinator() //nolint:contextcheck // The shared private Git store opens once for the engine, not for this call.
	view, mounted, err := recordedViewForBranch(coord, m.placement.stateRoot, jobID, root, adapter.LoadRecordedConnections)
	if err != nil {
		return stopped(heldAtRecord, err)
	}
	if coord != nil {
		if mounted {
			if err := coord.AdoptRecordedView(view); err != nil {
				return stopped(heldAtAdoption, err)
			}
		}
		report := coord.RecoverWorkerRuntime(ctx, jobID)
		if !report.Deletable() {
			return heldStop{step: heldAtRuntime, reason: report.Reason}, &recovery.RuntimeBlockedError{Report: report}
		}
		logWorkerRecovery(ctx, report)
	}
	if mounted {
		return stopped(heldAtRebuild, markBranchNeedsRebuild(m.placement.stateRoot, root))
	}
	meta, err := ReadBranchMeta(m.placement.stateRoot, root)
	if err != nil {
		return stopped(heldAtBranchMeta, err)
	}
	if meta.folderState() == folderMaterialized {
		m.offerMaterializedBranch(root, jobID, meta)
	}
	return heldStop{}, nil
}
