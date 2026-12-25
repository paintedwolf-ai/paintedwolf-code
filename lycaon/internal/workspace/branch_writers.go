package workspace

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/osprocess"
)

// branchPrograms ends the programs started in a branch. Tests hold such an end open.
var branchPrograms recovery.ProcessController = recovery.RecordedProcessController{}

// branchWriterLocks serialize the changes of each branch's writer record. Nobody
// waits for a program while holding one: a command that starts needs it too.
var branchWriterLocks sync.Map // branch root -> *sync.Mutex

func lockBranchWriters(root string) (unlock func()) {
	lock, _ := branchWriterLocks.LoadOrStore(root, &sync.Mutex{})
	lock.(*sync.Mutex).Lock()
	return lock.(*sync.Mutex).Unlock
}

// branchWritersPath names the record of the commands started in a branch that has
// no mounted view, whose recovery record would name them.
func branchWritersPath(branchRoot string) string {
	return filepath.Join(enginepaths.MetaDirForBranchRoot(branchRoot), "writers.json")
}

func loadBranchWriters(branchRoot string) ([]adapter.ProcessIdentity, error) {
	raw, err := os.ReadFile(branchWritersPath(branchRoot))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	var writers []adapter.ProcessIdentity
	if err == nil {
		err = json.Unmarshal(raw, &writers)
	}
	if err != nil {
		boot, _ := osprocess.BootID()
		return nil, recovery.OutlivedRecord(branchWritersPath(branchRoot), boot, err)
	}
	return writers, nil
}

func storeBranchWriters(root string, writers []adapter.ProcessIdentity) error {
	raw, err := json.Marshal(writers)
	if err != nil {
		return err
	}
	boot, _ := osprocess.BootID()
	if err := recovery.MarkRecordBoot(branchWritersPath(root), boot); err != nil {
		return err
	}
	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.PathLocation(branchWritersPath(root)), Source: bytes.NewReader(raw), Mode: 0o600,
	})
	return err
}

func recordBranchWriter(root string, writer adapter.ProcessIdentity) error {
	defer lockBranchWriters(root)()
	writers, err := loadBranchWriters(root)
	if err != nil {
		return err
	}
	return storeBranchWriters(root, append(recovery.StillRunning(writers), writer))
}

// forgetBranchWriters takes ended commands out of the record. It only removes the
// record unless another command has started, so a full volume does not stop it.
func forgetBranchWriters(root string, ended []adapter.ProcessIdentity) error {
	defer lockBranchWriters(root)()
	writers, err := loadBranchWriters(root)
	if err != nil {
		return err
	}
	writers = slices.DeleteFunc(writers, func(writer adapter.ProcessIdentity) bool { return slices.Contains(ended, writer) })
	if len(writers) == 0 {
		return recovery.ForgetRecord(branchWritersPath(root))
	}
	return storeBranchWriters(root, writers)
}

// endBranchWriters ends every program started in a branch, by an earlier engine
// too, before its folder may go. After an error the folder has to stay, and the
// next call tries again.
func endBranchWriters(ctx context.Context, branchRoot string) error {
	root := filepath.Clean(branchRoot)
	for {
		writers, err := loadBranchWriters(root)
		if err != nil || len(writers) == 0 {
			return err
		}
		if _, err := branchPrograms.SettleProcesses(ctx, string(enginepaths.BranchNameOf(root)), "", writers); err != nil {
			return fmt.Errorf("worker branch %s is still in use: %w", root, err)
		}
		if err := errors.Join(forgetBranchWriters(root, writers), ctx.Err()); err != nil {
			return err
		}
	}
}

// refuseUsedBranch looks whether a folder may go, without waiting for anything.
func refuseUsedBranch(branchRoot string) error {
	writers, err := loadBranchWriters(filepath.Clean(branchRoot))
	if err == nil && len(recovery.StillRunning(writers)) > 0 {
		err = ErrBranchInUse
	}
	return errors.Join(err, RefuseMountedBranch(branchRoot))
}

// ProgramsLeft reports whether a program started in a worker's folder may still
// run. A record that cannot be read proves nothing.
func (m *Manager) ProgramsLeft(branchRoot string) bool {
	if m == nil || strings.TrimSpace(branchRoot) == "" {
		return false
	}
	commands, err := commandsRunning(m.recoveryCoordinator(), branchRoot)
	return err != nil || commands > 0
}

// commandsRunning counts the commands that may still have a program in a worker's
// folder, by the folder's own records.
func commandsRunning(coord *recovery.Coordinator, branchRoot string) (int, error) {
	recorded, err := loadBranchWriters(filepath.Clean(branchRoot))
	if err != nil {
		return 0, err
	}
	if coord != nil {
		views, err := coord.ListMountIdentities(string(enginepaths.BranchNameOf(branchRoot)))
		if err != nil {
			return 0, err
		}
		for _, view := range views {
			recorded = append(recorded, view.RecordedProcesses...)
		}
	}
	return len(recovery.StillRunning(recorded)), nil
}
