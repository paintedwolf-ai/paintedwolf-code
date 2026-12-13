//go:build unix

package pythonruntime

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/fspath"
)

const (
	scratchParentLockName = ".pw-py-scratch.lock"
	scratchLeaseSuffix    = ".lease"
)

type scratchLease struct {
	dirPath   string
	leasePath string
	file      *os.File
}

// lockScratchParent acquires an exclusive OS flock on the common parent lock
// inside scratchRoot so creation and orphan discovery never race.
func lockScratchParent(scratchRoot string) (*os.File, error) {
	scratchRoot = strings.TrimSpace(scratchRoot)
	if scratchRoot == "" {
		scratchRoot = os.TempDir()
	}
	if err := os.MkdirAll(scratchRoot, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(scratchRoot, scratchParentLockName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func unlockScratchParent(f *os.File) {
	if f == nil {
		return
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	_ = f.Close()
}

// createLeasedScratchDir atomically creates a per-invocation scratch directory
// and acquires its sibling OS-held lease outside the guest-writable directory
// while holding the common parent lock.
func createLeasedScratchDir(scratchRoot string) (*scratchLease, error) {
	scratchRoot = strings.TrimSpace(scratchRoot)
	if scratchRoot == "" {
		scratchRoot = os.TempDir()
	}
	parentLock, err := lockScratchParent(scratchRoot)
	if err != nil {
		return nil, fmt.Errorf("lock scratch parent: %w", err)
	}
	defer unlockScratchParent(parentLock)

	invScratch, err := createFixedWidthScratchDir(scratchRoot)
	if err != nil {
		return nil, fmt.Errorf("create per-invocation scratch dir: %w", err)
	}
	leasePath := invScratch + scratchLeaseSuffix
	lf, err := os.OpenFile(leasePath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		_ = os.RemoveAll(invScratch)
		return nil, fmt.Errorf("create sibling scratch lease: %w", err)
	}
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = lf.Close()
		_ = os.Remove(leasePath)
		_ = os.RemoveAll(invScratch)
		return nil, fmt.Errorf("lock sibling scratch lease: %w", err)
	}
	return &scratchLease{
		dirPath:   invScratch,
		leasePath: leasePath,
		file:      lf,
	}, nil
}

// createFixedWidthScratchDir creates a per-invocation scratch directory with a
// constant-width hex suffix so deterministic runs receive identical TMPDIR
// path lengths across invocations.
func createFixedWidthScratchDir(scratchRoot string) (string, error) {
	var buf [8]byte
	for range 32 {
		if _, err := rand.Read(buf[:]); err != nil {
			return "", err
		}
		candidate := filepath.Join(scratchRoot, "pw-py-scratch-"+hex.EncodeToString(buf[:]))
		if err := os.Mkdir(candidate, 0o700); err != nil {
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return "", err
		}
		return candidate, nil
	}
	return "", fmt.Errorf("exhausted scratch dir candidates in %s", scratchRoot)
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
	if l == nil || l.file == nil {
		return
	}
	if l.dirPath != "" {
		_ = os.RemoveAll(l.dirPath)
	}
	if l.leasePath != "" {
		_ = os.Remove(l.leasePath)
	}
	_ = syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	_ = l.file.Close()
	l.file = nil
}

// cleanupStaleScratchLocked reclaims orphaned per-invocation scratch directories
// under scratchRoot using the common parent lock, holding each target's sibling
// lease through identity revalidation and removal, and failing closed on
// unexpected probe errors.
func cleanupStaleScratchPlatform(scratchRoot string) (int, error) {
	if scratchRoot == "" {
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
	defer unlockScratchParent(parentLock)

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
		lf, oerr := os.OpenFile(leasePath, os.O_CREATE|os.O_RDWR, 0o600)
		if oerr != nil {
			// Fail closed on unexpected probe failures.
			recordErr(oerr)
			continue
		}
		if flockErr := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); flockErr != nil {
			_ = lf.Close()
			if errors.Is(flockErr, syscall.EWOULDBLOCK) || errors.Is(flockErr, syscall.EAGAIN) {
				// Active invocation holds this lease; leave intact.
				continue
			}
			recordErr(flockErr)
			continue
		}

		// Revalidate directory identity while holding the exclusive sibling lease.
		curInfo, cerr := os.Lstat(dirPath)
		if cerr != nil || curInfo.Mode()&os.ModeSymlink != 0 || !curInfo.IsDir() {
			_ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)
			_ = lf.Close()
			if cerr != nil && !os.IsNotExist(cerr) {
				recordErr(cerr)
			}
			continue
		}
		if hasID {
			curDev, curIno, ok := fspath.StatDevIno(curInfo)
			if !ok || curDev != origDev || curIno != origIno {
				_ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)
				_ = lf.Close()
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
		_ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)
		_ = lf.Close()
	}

	return removed, firstErr
}
