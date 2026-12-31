package declindex

import (
	"errors"
	"os"
	"path/filepath"
)

// LstatInRoot stats path relative to root without following a symlink in any
// path component (neither parent directories nor the leaf).
func LstatInRoot(root *os.Root, path string) (os.FileInfo, error) {
	if root == nil {
		return nil, &os.PathError{Op: "lstat", Path: path, Err: os.ErrInvalid}
	}
	o := newRootFileOpener(root)
	defer func() { _ = o.Close() }()
	return lstatInRoot(root, o, path)
}

// lstatInRootWalk stats path relative to root without following a symlink in
// any path component by lstat'ing each parent prefix before the leaf.
func lstatInRootWalk(root *os.Root, path string) (os.FileInfo, error) {
	if root == nil {
		return nil, &os.PathError{Op: "lstat", Path: path, Err: os.ErrInvalid}
	}
	if path == "." {
		return root.Lstat(".")
	}
	slash := filepath.ToSlash(path)
	if err := validateRelPath(slash); err != nil {
		return nil, &os.PathError{Op: "lstat", Path: path, Err: err}
	}
	for i := 0; i < len(slash); i++ {
		if slash[i] != '/' {
			continue
		}
		prefix := slash[:i]
		fi, err := root.Lstat(filepath.FromSlash(prefix))
		if err != nil {
			return nil, err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return nil, &os.PathError{Op: "lstat", Path: path, Err: errSymlinkComponent}
		}
		if !fi.IsDir() {
			return nil, &os.PathError{Op: "lstat", Path: path, Err: errNotDirComponent}
		}
	}
	return root.Lstat(filepath.FromSlash(slash))
}

// isPathNotInInventoryErr reports whether err from lstatInRoot proves the
// path is not an indexable entry in the root: missing, traverses or ends at a
// symlink, or traverses a non-directory component.
func isPathNotInInventoryErr(err error) bool {
	return errors.Is(err, os.ErrNotExist) ||
		isSymlinkOrEscapeErr(err) ||
		errors.Is(err, errSymlinkComponent) ||
		isNotDirErr(err) ||
		errors.Is(err, errNotDirComponent)
}
