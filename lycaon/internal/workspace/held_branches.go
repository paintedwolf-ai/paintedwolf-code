package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
)

// Hold says why a folder is held. With neither fact its view could not be recovered.
type Hold struct {
	// Commands counts the recorded commands that still run in the folder.
	Commands int
	// RecordUnreadable says that nobody knows what runs there, since a record of it
	// cannot be read. Nothing it named outlives a restart of the computer.
	RecordUnreadable bool
}

func holdFor(err error) Hold {
	var running commandsRunningError
	errors.As(err, &running)
	return Hold{Commands: int(running), RecordUnreadable: errors.Is(err, recovery.ErrRecordUnreadable)}
}

// heldBranch is a folder that engine start could not settle: a program of an earlier
// engine may still use it, or a record of it cannot be read. It is held for every job
// that would run in it, not only for the one that was running.
type heldBranch struct {
	mu      sync.Mutex
	recover func(context.Context) error
	// hold is what the last look found.
	hold atomic.Pointer[Hold]
	// failure is what the last recovery failed with, reported once and not every round.
	failure string
}

func (h *heldBranch) waitsFor(err error) Hold {
	hold := holdFor(err)
	h.hold.Store(&hold)
	return hold
}

var heldBranches sync.Map // branch root -> *heldBranch

// BranchHeld reports whether a branch still waits for its recovery, and what for as
// far as the last recovery found. It looks at no record itself.
func BranchHeld(branchRoot string) (Hold, bool) {
	value, held := heldBranches.Load(filepath.Clean(branchRoot))
	if !held {
		return Hold{}, false
	}
	return *value.(*heldBranch).hold.Load(), true
}

// AnyBranchHeld reports whether some branch waits for its recovery.
func AnyBranchHeld() bool {
	held := false
	heldBranches.Range(func(any, any) bool { held = true; return false })
	return held
}

// commandsRunningError says how many commands keep a branch in use.
type commandsRunningError int

func (e commandsRunningError) Error() string {
	return fmt.Sprintf("%d commands still run in the worker branch", int(e))
}

func (e commandsRunningError) Unwrap() error { return ErrBranchInUse }

// RecoverHeldBranches recovers and frees every held branch in which no program is
// left, and reports whether it freed one, so that the jobs waiting for it can start.
// The queue's maintenance calls it; nobody waits for it. It returns only failures
// that the round before did not have.
func RecoverHeldBranches(ctx context.Context) (freed bool, err error) {
	var errs []error
	heldBranches.Range(func(root, value any) bool {
		held := value.(*heldBranch)
		held.mu.Lock()
		defer held.mu.Unlock()
		err := held.recover(ctx)
		if err == nil {
			heldBranches.CompareAndDelete(root, value)
			freed = true
		} else if hold := held.waitsFor(err); hold.Commands == 0 && err.Error() != held.failure {
			held.failure = err.Error()
			errs = append(errs, err)
		}
		return ctx.Err() == nil
	})
	return freed, errors.Join(errs...)
}

// holdUnrecovered holds the branches that engine start could not recover. recoverHeld
// finishes one of them later.
func holdUnrecovered(trees []JobTree, reports []recovery.WorkerRuntimeReport, coord *recovery.Coordinator, recoverHeld func(context.Context, string) error) {
	roots := make(map[enginepaths.BranchName]string, len(trees))
	for _, tree := range trees {
		roots[tree.Name] = filepath.Clean(tree.Root)
	}
	for _, report := range reports {
		root, ok := roots[report.Branch]
		if report.Deletable() || !ok {
			continue
		}
		held := &heldBranch{recover: func(ctx context.Context) error { return recoverHeld(ctx, root) }}
		held.waitsFor(errors.Join(report.Err, refuseRunning(coord, root)))
		heldBranches.Store(root, held)
	}
}

// refuseRunning fails while a recorded command of a branch may still run.
func refuseRunning(coord *recovery.Coordinator, root string) error {
	commands, err := commandsRunning(coord, root)
	if err == nil && commands > 0 {
		err = commandsRunningError(commands)
	}
	return err
}

// recoverHeldBranch finishes for one branch what engine start could not.
func (m *Manager) recoverHeldBranch(ctx context.Context, root string) error {
	if err := branchVolumeAvailable(root); err != nil {
		return err // whether the folder is there shows once its volume is back
	}
	if _, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) {
		return nil // it has gone with its job
	}
	coord := m.recoveryCoordinator() //nolint:contextcheck // The shared private Git store opens once for the engine, not for this call.
	if err := refuseRunning(coord, root); err != nil {
		return err
	}
	// Whoever is still recorded has ended, so this only clears the record.
	if err := endBranchWriters(ctx, root); err != nil {
		return err
	}
	view, mounted, err := recordedViewForBranch(m.branchRoot, root)
	if err != nil {
		return err
	}
	if coord != nil {
		if mounted {
			if err := coord.AdoptRecordedView(view); err != nil {
				return err
			}
		}
		report := coord.RecoverWorkerRuntime(ctx, string(enginepaths.BranchNameOf(root)))
		if !report.Deletable() {
			return &recovery.RuntimeBlockedError{Report: report}
		}
		logWorkerRecovery(ctx, report)
	}
	if mounted {
		return markBranchNeedsRebuild(root)
	}
	return m.offerMaterializedBranch(ctx, root)
}
