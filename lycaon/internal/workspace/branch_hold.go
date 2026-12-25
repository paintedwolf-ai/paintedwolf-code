package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/lycaon/lycaon/internal/filelock"
	"github.com/lycaon/lycaon/internal/workcount"
)

// A branch has three locks, and everyone takes those it needs in this order:
//
//  1. Its use. Readers share it; a removal has it alone.
//  2. Its preparation, within this process. Whoever fills the branch shares it; a removal has it alone.
//  3. Its provisioning. One caller that fills or removes the branch has it.
//
// A caller that holds one of them gives it back before it asks for a removal's hold, and judges again
// under that hold. So no two callers wait for each other.
const (
	branchUseLockSuffix = ".use.lock"
	provisionLockSuffix = ".provision.lock"

	branchLockPoll = 10 * time.Millisecond
)

// ErrBranchInUse reports a branch tree some reader currently holds.
var ErrBranchInUse = errors.New("worker branch is in use")

// BranchHold is the right to fill or remove one branch. Nothing else fills or removes it before Release,
// so what is read of the branch under a hold stays true until the caller changes it.
type BranchHold struct {
	root  string
	files []heldLockFile
	// after are the releases of the locks within this process.
	after []func()
	// gone says that nothing is left at the branch's place, so its lock files go too.
	gone     bool
	released bool
}

type heldLockFile struct {
	path string
	file *os.File
}

// Root is the branch's directory.
func (h *BranchHold) Root() string { return h.root }

// JobID names the branch.
func (h *BranchHold) JobID() string { return jobIDForBranch(h.root) }

// Release gives the branch back. It is safe to call more than once.
func (h *BranchHold) Release() {
	if h == nil || h.released {
		return
	}
	h.released = true
	for _, lock := range slices.Backward(h.files) {
		if h.gone {
			_ = os.Remove(lock.path)
		}
		_ = filelock.Unlock(lock.file)
		_ = lock.file.Close()
	}
	for _, release := range slices.Backward(h.after) {
		release()
	}
}

// HoldBranch takes a branch for its removal. It waits for nobody: a branch that someone reads or fills is
// ErrBranchInUse, and reconciliation removes it later.
func HoldBranch(root string) (*BranchHold, error) {
	return holdBranch(root, tryBranchReconcile)
}

// holdBranchOncePrepared is HoldBranch for reconciliation, which waits for a preparation in this process
// and judges what that leaves.
func holdBranchOncePrepared(ctx context.Context, root string) (*BranchHold, error) {
	return holdBranch(root, func(jobID string) (func(), error) { return acquireBranchReconcile(ctx, jobID) })
}

func holdBranch(root string, reconcile func(jobID string) (release func(), err error)) (*BranchHold, error) {
	root, err := cleanBranchRoot(root)
	if err != nil {
		return nil, err
	}
	if err := branchVolumeAvailable(root); err != nil {
		return nil, err
	}
	hold := &BranchHold{root: root}
	if err := hold.takeUse(root); err != nil {
		hold.Release()
		return nil, err
	}
	release, err := reconcile(hold.JobID())
	if err != nil {
		hold.Release()
		return nil, err
	}
	hold.after = append(hold.after, release)
	if err := hold.tryFile(root + provisionLockSuffix); err != nil {
		hold.Release()
		return nil, err
	}
	return hold, nil
}

// holdForPreparation takes a branch for filling it.
func holdForPreparation(ctx context.Context, root string) (*BranchHold, error) {
	hold := &BranchHold{root: root}
	release, err := AcquireBranchPreparation(ctx, hold.JobID())
	if err != nil {
		return nil, err
	}
	hold.after = append(hold.after, release)
	if err := hold.waitForFile(ctx, root+provisionLockSuffix); err != nil {
		hold.Release()
		return nil, err
	}
	return hold, nil
}

// moveTo goes on with the place that was chosen for the same branch.
func (h *BranchHold) moveTo(ctx context.Context, root string) error {
	if root == h.root {
		return nil
	}
	if err := h.waitForFile(ctx, root+provisionLockSuffix); err != nil {
		return err
	}
	h.root = root
	return nil
}

// tryAlso takes another place of the same branch, and reports false while someone else has it.
func (h *BranchHold) tryAlso(root string) (bool, error) {
	err := h.takeUse(root)
	if err == nil {
		err = h.tryFile(root + provisionLockSuffix)
	}
	if errors.Is(err, ErrBranchInUse) {
		return false, nil
	}
	return err == nil, err
}

func (h *BranchHold) takeUse(root string) error {
	path := root + branchUseLockSuffix
	if h.holds(path) {
		return nil
	}
	inProcess := branchUseLock(root)
	if !inProcess.TryLock() {
		return ErrBranchInUse
	}
	file, err := lockFileAt(path, filelock.TryExclusive)
	if err != nil {
		inProcess.Unlock()
		return err
	}
	h.files = append(h.files, heldLockFile{path: path, file: file})
	h.after = append(h.after, inProcess.Unlock)
	return nil
}

func (h *BranchHold) tryFile(path string) error {
	if h.holds(path) {
		return nil
	}
	file, err := lockFileAt(path, filelock.TryExclusive)
	if err != nil {
		return err
	}
	h.files = append(h.files, heldLockFile{path: path, file: file})
	return nil
}

func (h *BranchHold) waitForFile(ctx context.Context, path string) error {
	if h.holds(path) {
		return nil
	}
	file, err := waitForLockFile(ctx, func() (*os.File, error) { return lockFileAt(path, filelock.TryExclusive) })
	if err != nil {
		return err
	}
	h.files = append(h.files, heldLockFile{path: path, file: file})
	return nil
}

func (h *BranchHold) holds(path string) bool {
	return slices.ContainsFunc(h.files, func(lock heldLockFile) bool { return lock.path == path })
}

// waitForLockFile repeats try, which reports ErrBranchInUse while someone else has the lock.
func waitForLockFile(ctx context.Context, try func() (*os.File, error)) (*os.File, error) {
	ticker := time.NewTicker(branchLockPoll)
	defer ticker.Stop()
	tick := workcount.StartPoll(ctx, "workspace.waitForLockFile", branchLockPoll)
	defer tick.Stop()
	for {
		file, err := try()
		if !errors.Is(err, ErrBranchInUse) {
			return file, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
			tick.Wake()
		}
	}
}

// lockFileAt locks the file at path. A removal deletes the lock files it holds, so a lock on a file that
// is no longer at path excludes nobody: it is given back, and the file that is there now is locked.
func lockFileAt(path string, take func(*os.File) (bool, error)) (*os.File, error) {
	for {
		file, err := filelock.Open(path)
		if err != nil {
			return nil, err
		}
		held, err := take(file)
		if err == nil && !held {
			err = fmt.Errorf("%w: %s", ErrBranchInUse, filepath.Base(path))
		}
		var current bool
		if err == nil {
			current, err = isFileAt(file, path)
		}
		if err == nil && current {
			return file, nil
		}
		_ = file.Close()
		if err != nil {
			return nil, err
		}
	}
}

func isFileAt(file *os.File, path string) (bool, error) {
	held, err := file.Stat()
	if err != nil {
		return false, err
	}
	there, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil && os.SameFile(held, there), err
}
