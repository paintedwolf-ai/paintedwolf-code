package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/filelock"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/workcount"
	"github.com/lycaon/lycaon/internal/workerplacement"
)

const branchUseLockSuffix = ".use.lock"

// ErrBranchInUse reports a branch tree some reader currently holds.
var ErrBranchInUse = errors.New("worker branch is in use")

// TouchBranchUse records that something read or extended the branch tree now.
func TouchBranchUse(stateRoot, branchRoot string) {
	branchRoot = strings.TrimSpace(branchRoot)
	if branchRoot == "" {
		return
	}
	project, err := openBranchProject(stateRoot, branchRoot, true)
	if err != nil {
		return
	}
	defer func() { _ = project.Close() }()
	name := filepath.Base(branchRoot) + enginepaths.JobMetaDirSuffix
	if err := project.Mkdir(name, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return
	}
	meta, err := workerplacement.OpenDirectory(project, name)
	if err != nil {
		return
	}
	defer func() { _ = meta.Close() }()
	stamp, err := meta.OpenFile(enginepaths.WorkerLastUse.Name(), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err == nil {
		_ = stamp.Close()
	} else if !errors.Is(err, os.ErrExist) {
		return
	} else if info, err := meta.Lstat(enginepaths.WorkerLastUse.Name()); err != nil || !info.Mode().IsRegular() {
		return
	}
	now := time.Now()
	_ = meta.Chtimes(enginepaths.WorkerLastUse.Name(), now, now)
}

func branchStamp(meta *os.Root) (time.Time, error) {
	if meta == nil {
		return time.Time{}, nil
	}
	info, err := adapter.BoundedLstatIn(meta, enginepaths.WorkerLastUse.Name())
	if errors.Is(err, os.ErrNotExist) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	if !info.Mode().IsRegular() {
		return time.Time{}, os.ErrInvalid
	}
	return info.ModTime(), nil
}

// branchUseLocks are the in-process half of the use lease, keyed by tree root.
var branchUseLocks = struct {
	mu     sync.Mutex
	byRoot map[string]*sync.RWMutex
}{byRoot: map[string]*sync.RWMutex{}}

func branchUseLock(branchRoot string) *sync.RWMutex {
	branchUseLocks.mu.Lock()
	defer branchUseLocks.mu.Unlock()
	lock, ok := branchUseLocks.byRoot[branchRoot]
	if !ok {
		lock = &sync.RWMutex{}
		branchUseLocks.byRoot[branchRoot] = lock
	}
	return lock
}

// AcquireBranchUse takes a shared lease on the branch tree. Eviction cannot
// proceed while any lease is held, so readers hold one for as long as they
// read. The wait is bounded only by ctx.
func AcquireBranchUse(ctx context.Context, stateRoot, branchRoot string) (release func(), err error) {
	branchRoot, err = cleanBranchRoot(branchRoot)
	if err != nil {
		return nil, err
	}
	project, err := openBranchProject(stateRoot, branchRoot, true)
	if err != nil {
		return nil, err
	}
	defer func() { _ = project.Close() }()
	inProcess := branchUseLock(branchRoot)
	inProcess.RLock()
	file, err := openBranchLock(project, filepath.Base(branchRoot)+branchUseLockSuffix)
	if err != nil {
		inProcess.RUnlock()
		return nil, err
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	tick := workcount.StartPoll(ctx, "workspace.AcquireBranchUse", 10*time.Millisecond)
	defer tick.Stop()
	for {
		held, lockErr := filelock.TryShared(file)
		if lockErr != nil {
			_ = file.Close()
			inProcess.RUnlock()
			return nil, lockErr
		}
		if held {
			if err := checkHeldLock(project, file); err != nil {
				_ = file.Close()
				inProcess.RUnlock()
				return nil, err
			}
			return func() {
				_ = filelock.Unlock(file)
				_ = file.Close()
				inProcess.RUnlock()
			}, nil
		}
		select {
		case <-ctx.Done():
			_ = file.Close()
			inProcess.RUnlock()
			return nil, ctx.Err()
		case <-ticker.C:
			tick.Wake()
		}
	}
}

// tryExclusiveBranchUse takes the lease exclusively without waiting; a held
// lease means the tree is in use and eviction steps aside.
func tryExclusiveBranchUse(project *os.Root, branchRoot string) (release func(), err error) {
	inProcess := branchUseLock(branchRoot)
	if !inProcess.TryLock() {
		return nil, ErrBranchInUse
	}
	file, err := openBranchLock(project, filepath.Base(branchRoot)+branchUseLockSuffix)
	if err != nil {
		inProcess.Unlock()
		return nil, err
	}
	held, err := filelock.TryExclusive(file)
	if err != nil {
		_ = file.Close()
		inProcess.Unlock()
		return nil, err
	}
	if !held {
		_ = file.Close()
		inProcess.Unlock()
		return nil, ErrBranchInUse
	}
	if err := checkHeldLock(project, file); err != nil {
		_ = file.Close()
		inProcess.Unlock()
		return nil, err
	}
	return func() {
		_ = filelock.Unlock(file)
		_ = file.Close()
		inProcess.Unlock()
	}, nil
}

// removeBranchLocks drops the lock files that sit beside a branch tree.
func removeBranchLocks(stateRoot, branchRoot string) {
	project, err := openBranchProject(stateRoot, branchRoot, false)
	if err != nil {
		return
	}
	defer func() { _ = project.Close() }()
	removeHeldLocks(project, BranchName(branchRoot))
}

// BranchTreePresent reports whether the branch tree is on disk and, when it
// carries an eviction record, that the record says the snapshot is complete.
// A tree with no record was never evicted and reads as present.
func BranchTreePresent(branchRoot string) bool {
	branchRoot, err := cleanBranchRoot(branchRoot)
	if err != nil {
		return false
	}
	info, err := os.Lstat(branchRoot)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return false
	}
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(branchRoot))
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	return meta.folderState().finished()
}

// HoldBranchAddress excludes both eviction and provisioning, even when
// only the metadata remains. Use the same lock order as eviction.
func HoldBranchAddress(ctx context.Context, stateRoot, root string) (func(), error) {
	use, err := AcquireBranchUse(ctx, stateRoot, root)
	if err != nil {
		return nil, err
	}
	lock, err := acquireWorkspaceProvisionLock(ctx, stateRoot, root)
	if err != nil {
		use()
		return nil, err
	}
	return func() {
		lock.close()
		use()
	}, nil
}
