package declindex

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
)

// rootFileOpener opens regular files relative to a held os.Root using a single
// root directory descriptor and platform single-call symlink-rejecting open
// primitives (openat with O_NOFOLLOW_ANY on Darwin, openat2 with
// RESOLVE_NO_SYMLINKS|RESOLVE_BENEATH on Linux).
//
// It never caches intermediate parent directory handles and falls back cleanly
// to osRoot.Open whenever no platform fast-path descriptor is available or
// supported.
type rootFileOpener struct {
	osRoot   *os.Root
	rootFD   int
	fallback atomic.Bool

	// beforeOpen is a test-only hook invoked after pre-open Lstat and right
	// before Open in openRegularInRoot.
	beforeOpen func(fsPath string)
	// openHook is a test-only hook that can return a transient open error
	// without mutating the target file's metadata on disk.
	openHook func(fsPath string) error
}

// newRootFileOpener creates an opener anchored to osRoot. Callers must invoke
// Close before closing osRoot.
func newRootFileOpener(osRoot *os.Root) *rootFileOpener {
	o := &rootFileOpener{
		osRoot: osRoot,
		rootFD: -1,
	}
	o.initRootFD()
	return o
}

// Close releases the held root directory descriptor, if any.
func (o *rootFileOpener) Close() error {
	if o == nil {
		return nil
	}
	return o.closeRootFD()
}

// openRegularInRoot opens fsPath relative to osRoot via opener when available,
// falling back to osRoot.Open after validating the relative path.
func openRegularInRoot(osRoot *os.Root, opener *rootFileOpener, fsPath string) (*os.File, error) {
	if opener != nil {
		if opener.beforeOpen != nil {
			opener.beforeOpen(fsPath)
		}
		if opener.openHook != nil {
			if err := opener.openHook(fsPath); err != nil {
				return nil, err
			}
		}
		return opener.Open(fsPath)
	}
	if err := validateRelPath(filepath.ToSlash(fsPath)); err != nil {
		return nil, &os.PathError{Op: "open", Path: fsPath, Err: err}
	}
	return openRootFallback(osRoot, fsPath)
}

// validateRelPath strictly validates a clean slash-separated relative path
// before passing it to openat/openat2. It rejects empty paths, NUL bytes,
// leading/trailing/repeated slashes, ".", and "..".
func validateRelPath(relPath string) error {
	if relPath == "" || strings.IndexByte(relPath, 0) >= 0 {
		return os.ErrInvalid
	}
	if relPath[0] == '/' || relPath[len(relPath)-1] == '/' {
		return os.ErrInvalid
	}
	start := 0
	for i := 0; i <= len(relPath); i++ {
		if i < len(relPath) && relPath[i] != '/' {
			continue
		}
		seg := relPath[start:i]
		if seg == "" || seg == "." || seg == ".." {
			return os.ErrInvalid
		}
		start = i + 1
	}
	return nil
}
