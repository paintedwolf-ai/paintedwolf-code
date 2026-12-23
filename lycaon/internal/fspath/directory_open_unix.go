//go:build unix

package fspath

import "syscall"

// DirectoryOpenFlags requests read access only to a directory. A replacement
// FIFO must never wait for a writer between an identity check and an open.
const DirectoryOpenFlags = syscall.O_RDONLY | syscall.O_DIRECTORY

// DirectoryRootPath makes every untrusted component a directory operand.
// Go's Unix Root.OpenRoot uses O_DIRECTORY only for intermediate components.
// Preserve the final dot literally so even a substituted FIFO is rejected
// before the open can block. A bare trailing slash only pre-stats the leaf.
// This does not replace the caller's no-link and identity checks.
func DirectoryRootPath(path string) string {
	if path == "" || path == "." {
		return path
	}
	return path + "/."
}
