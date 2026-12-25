//go:build unix

package fseffect

import (
	"errors"
	"os"
	"syscall"
)

// FileLock holds an open OS file descriptor with an exclusive advisory flock.
type FileLock struct {
	file *os.File
}

// SupportsFileLock reports whether this platform provides OS-held advisory
// file locks.
func SupportsFileLock() bool { return true }

// LockFile opens or creates path (0o600) and acquires a blocking exclusive
// advisory flock on it.
func LockFile(path string) (*FileLock, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &FileLock{file: f}, nil
}

// CreateExclusiveFileLock exclusively creates path (O_CREATE|O_EXCL|O_RDWR,
// 0o600) and acquires a nonblocking exclusive advisory flock on it. If flock
// fails, the newly created file is removed before returning.
func CreateExclusiveFileLock(path string) (*FileLock, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return nil, err
	}
	return &FileLock{file: f}, nil
}

// TryLockFile opens or creates path (0o600) and attempts a nonblocking
// exclusive advisory flock. Returns ErrFileLockBusy if already held.
func TryLockFile(path string) (*FileLock, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, ErrFileLockBusy
		}
		return nil, err
	}
	return &FileLock{file: f}, nil
}

// Unlock releases the exclusive advisory flock and closes the underlying
// descriptor. Calling Unlock on a nil or already-unlocked FileLock is a no-op.
func (l *FileLock) Unlock() error {
	if l == nil || l.file == nil {
		return nil
	}
	f := l.file
	l.file = nil
	uerr := syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	cerr := f.Close()
	return errors.Join(uerr, cerr)
}
