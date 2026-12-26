//go:build !darwin && !linux

package declindex

import (
	"errors"
	"os"
	"path/filepath"
)

var (
	errSymlinkComponent = errors.New("symlink in path")
	errNotDirComponent  = errors.New("not a directory")
)

func (o *rootFileOpener) initRootFD() {}

func (o *rootFileOpener) closeRootFD() error { return nil }

func isSymlinkOrEscapeErr(error) bool { return false }

func isNotDirErr(error) bool { return false }

func openRootFallback(osRoot *os.Root, fsPath string) (*os.File, error) {
	return osRoot.Open(fsPath)
}

// Open validates fsPath and delegates directly to osRoot.Open on platforms
// without single-call symlink-rejecting openat/openat2 support.
func (o *rootFileOpener) Open(fsPath string) (*os.File, error) {
	if err := validateRelPath(filepath.ToSlash(fsPath)); err != nil {
		return nil, &os.PathError{Op: "open", Path: fsPath, Err: err}
	}
	if o == nil || o.osRoot == nil {
		return nil, &os.PathError{Op: "open", Path: fsPath, Err: os.ErrInvalid}
	}
	return o.osRoot.Open(fsPath)
}
