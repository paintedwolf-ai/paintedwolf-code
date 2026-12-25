//go:build !unix

package fspath

import "os"

// DirectoryOpenFlags retains the native read-only open on non-Unix systems.
const DirectoryOpenFlags = os.O_RDONLY

// DirectoryRootPath preserves native root spelling on non-Unix systems.
func DirectoryRootPath(path string) string { return path }
