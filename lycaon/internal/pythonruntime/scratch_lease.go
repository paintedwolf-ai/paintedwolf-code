package pythonruntime

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
)

const (
	scratchParentLockName = ".pw-py-scratch.lock"
	scratchLeaseSuffix    = ".lease"
)

type scratchLease struct {
	dirPath   string
	leasePath string
	lock      *fseffect.FileLock
}

// lockScratchParent acquires an exclusive OS flock on the common parent lock
// inside scratchRoot so creation and orphan discovery never race.
func lockScratchParent(scratchRoot string) (*fseffect.FileLock, error) {
	scratchRoot = strings.TrimSpace(scratchRoot)
	if scratchRoot == "" {
		scratchRoot = os.TempDir()
	}
	if err := os.MkdirAll(scratchRoot, 0o700); err != nil {
		return nil, err
	}
	return fseffect.LockFile(filepath.Join(scratchRoot, scratchParentLockName))
}

// createLeasedScratchDir atomically creates a per-invocation scratch directory
// and, on platforms supporting OS-held advisory locks, acquires its sibling
// lease outside the guest-writable directory while holding the parent lock.
func createLeasedScratchDir(scratchRoot string, entropy Entropy) (*scratchLease, error) {
	scratchRoot = strings.TrimSpace(scratchRoot)
	if scratchRoot == "" {
		scratchRoot = os.TempDir()
	}
	if !fseffect.SupportsFileLock() {
		if err := os.MkdirAll(scratchRoot, 0o700); err != nil {
			return nil, err
		}
		seed, err := scratchDirSeed(entropy)
		if err != nil {
			return nil, fmt.Errorf("seed per-invocation scratch dir: %w", err)
		}
		for attempt := uint64(0); attempt < maxScratchDirAttempts; attempt++ {
			invScratch := scratchCandidatePath(scratchRoot, seed, attempt)
			if err := os.Mkdir(invScratch, 0o700); err != nil {
				if errors.Is(err, os.ErrExist) {
					continue
				}
				return nil, fmt.Errorf("create per-invocation scratch dir: %w", err)
			}
			return &scratchLease{dirPath: invScratch}, nil
		}
		return nil, fmt.Errorf("create per-invocation scratch dir: exhausted candidates in %s", scratchRoot)
	}

	parentLock, err := lockScratchParent(scratchRoot)
	if err != nil {
		return nil, fmt.Errorf("lock scratch parent: %w", err)
	}
	defer func() { _ = parentLock.Unlock() }()

	seed, err := scratchDirSeed(entropy)
	if err != nil {
		return nil, fmt.Errorf("seed per-invocation scratch dir: %w", err)
	}
	for attempt := uint64(0); attempt < maxScratchDirAttempts; attempt++ {
		invScratch := scratchCandidatePath(scratchRoot, seed, attempt)
		if err := os.Mkdir(invScratch, 0o700); err != nil {
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return nil, fmt.Errorf("create per-invocation scratch dir: %w", err)
		}
		leasePath := invScratch + scratchLeaseSuffix
		lock, err := fseffect.CreateExclusiveFileLock(leasePath)
		if err != nil {
			_ = os.Remove(invScratch)
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return nil, fmt.Errorf("create sibling scratch lease: %w", err)
		}
		return &scratchLease{
			dirPath:   invScratch,
			leasePath: leasePath,
			lock:      lock,
		}, nil
	}
	return nil, fmt.Errorf("create per-invocation scratch dir: exhausted candidates in %s", scratchRoot)
}

func (l *scratchLease) Dir() string {
	if l == nil {
		return ""
	}
	return l.dirPath
}

// Release removes the invocation scratch directory and sibling lease file while
// still holding the exclusive OS lease, then unlocks and closes the lease fd.
func (l *scratchLease) Release() {
	if l == nil {
		return
	}
	if !fseffect.SupportsFileLock() {
		if l.dirPath != "" {
			_ = os.RemoveAll(l.dirPath)
			l.dirPath = ""
		}
		return
	}
	if l.lock == nil {
		return
	}
	if l.dirPath != "" {
		_ = os.RemoveAll(l.dirPath)
	}
	if l.leasePath != "" {
		_ = os.Remove(l.leasePath)
	}
	_ = l.lock.Unlock()
	l.lock = nil
}

// cleanupStaleScratchPlatform reclaims orphaned per-invocation scratch
// directories under scratchRoot using the common parent lock, holding each
// target's sibling lease through identity revalidation and removal, and
// failing closed on unexpected probe errors.
func cleanupStaleScratchPlatform(scratchRoot string) (int, error) {
	if !fseffect.SupportsFileLock() || scratchRoot == "" {
		return 0, nil
	}
	if _, err := os.Stat(scratchRoot); err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	parentLock, err := lockScratchParent(scratchRoot)
	if err != nil {
		return 0, err
	}
	defer func() { _ = parentLock.Unlock() }()

	entries, err := os.ReadDir(scratchRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}

	removed := 0
	var firstErr error
	recordErr := func(e error) {
		if firstErr == nil && e != nil {
			firstErr = e
		}
	}

	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "pw-py-scratch-") || strings.HasSuffix(name, scratchLeaseSuffix) {
			continue
		}
		dirPath := filepath.Join(scratchRoot, name)
		info, lerr := os.Lstat(dirPath)
		if lerr != nil {
			if os.IsNotExist(lerr) {
				continue
			}
			recordErr(lerr)
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			continue
		}
		origDev, origIno, hasID := fspath.StatDevIno(info)

		leasePath := dirPath + scratchLeaseSuffix
		lock, oerr := fseffect.TryLockFile(leasePath)
		if oerr != nil {
			if errors.Is(oerr, fseffect.ErrFileLockBusy) {
				// Active invocation holds this lease; leave intact.
				continue
			}
			// Fail closed on unexpected probe failures.
			recordErr(oerr)
			continue
		}

		// Revalidate directory identity while holding the exclusive sibling lease.
		curInfo, cerr := os.Lstat(dirPath)
		if cerr != nil || curInfo.Mode()&os.ModeSymlink != 0 || !curInfo.IsDir() {
			_ = lock.Unlock()
			if cerr != nil && !os.IsNotExist(cerr) {
				recordErr(cerr)
			}
			continue
		}
		if hasID {
			curDev, curIno, ok := fspath.StatDevIno(curInfo)
			if !ok || curDev != origDev || curIno != origIno {
				_ = lock.Unlock()
				continue
			}
		}

		rmErr := os.RemoveAll(dirPath)
		if rmErr != nil {
			recordErr(rmErr)
		} else {
			_ = os.Remove(leasePath)
			removed++
		}
		_ = lock.Unlock()
	}

	return removed, firstErr
}
