//go:build unix

package pythonruntime

import (
	"os"
	"path/filepath"
	"syscall"
)

const scratchLeaseFileName = ".pw-py-lease"

type scratchLease struct {
	file *os.File
}

// acquireScratchLease holds an OS-managed advisory flock on a lease file inside
// a private per-invocation temp directory. If the process crashes, the OS kernel
// releases the lock automatically so CleanupStaleScratch can safely reclaim it
// without touching live invocations' directories.
func acquireScratchLease(dir string) (*scratchLease, error) {
	f, err := os.OpenFile(filepath.Join(dir, scratchLeaseFileName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &scratchLease{file: f}, nil
}

func (l *scratchLease) Release() {
	if l == nil || l.file == nil {
		return
	}
	_ = syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	_ = l.file.Close()
	l.file = nil
}

// isScratchDirLeaseHeld reports whether dir currently has an OS-held active
// invocation lease. Returns false when no lease file exists or when the lock
// can be acquired (indicating an orphaned directory from a crashed process).
func isScratchDirLeaseHeld(dir string) bool {
	f, err := os.OpenFile(filepath.Join(dir, scratchLeaseFileName), os.O_RDWR, 0o600)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return true
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}
