package fseffect

import "errors"

// ErrFileLockBusy is returned by TryLockFile when another holder already holds
// the exclusive advisory lock on the path.
var ErrFileLockBusy = errors.New("file lock busy")
