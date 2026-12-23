//go:build !unix

package fseffect

import "errors"

// FileLock holds an open OS file descriptor with an exclusive advisory lock on
// platforms that support it.
type FileLock struct{}

var errFileLockUnsupported = errors.New("advisory file locks unavailable on this platform")

// SupportsFileLock reports whether this platform provides OS-held advisory
// file locks.
func SupportsFileLock() bool { return false }

// LockFile returns an error on platforms without advisory flock support.
func LockFile(string) (*FileLock, error) { return nil, errFileLockUnsupported }

// CreateExclusiveFileLock returns an error on platforms without advisory flock
// support.
func CreateExclusiveFileLock(string) (*FileLock, error) { return nil, errFileLockUnsupported }

// TryLockFile returns an error on platforms without advisory flock support.
func TryLockFile(string) (*FileLock, error) { return nil, errFileLockUnsupported }

// Unlock is a no-op on platforms without advisory flock support.
func (*FileLock) Unlock() error { return nil }
