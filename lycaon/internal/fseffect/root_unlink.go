package fseffect

import "errors"

// Sentinel errors returned by RemoveRootEntry so callers outside platform
// adapters can map removal outcomes without importing syscall or x/sys/unix.
var (
	ErrRootNotExist = errors.New("root entry does not exist")
	ErrRootNotDir   = errors.New("root entry is not a directory")
	ErrRootIsDir    = errors.New("root entry is a directory")
	ErrRootNotEmpty = errors.New("root directory is not empty")
	ErrRootPerm     = errors.New("root entry operation not permitted")
	ErrRootAccess   = errors.New("root entry permission denied")
	ErrRootInvalid  = errors.New("root entry invalid argument")
)
