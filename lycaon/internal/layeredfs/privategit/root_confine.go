package privategit

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// rootPathLeaves reports whether reaching rel inside root would leave root or pass through a
// link: rel is not local, or a component before the last is a symlink. With followFinal the last
// component must not be a symlink either. A missing or non-directory component does not leave
// root; the operation on rel reports it as not found or not a directory.
func rootPathLeaves(root *os.Root, rel string, followFinal bool) (bool, error) {
	if !filepath.IsLocal(rel) {
		return true, nil
	}
	parts := strings.Split(filepath.ToSlash(filepath.Clean(rel)), "/")
	last := len(parts) - 1
	for i := range parts {
		if i == last && !followFinal {
			break
		}
		info, err := root.Lstat(filepath.FromSlash(strings.Join(parts[:i+1], "/")))
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return true, nil
		}
		if i < last && !info.IsDir() {
			return false, nil
		}
	}
	return false, nil
}

// confineRootPath refuses rel with escape before any os.Root call resolves it, so those calls
// never need to follow a parent or link component and fail only for ordinary reasons.
func confineRootPath(root *os.Root, rel string, escape error) error {
	leaves, err := rootPathLeaves(root, rel, false)
	if err != nil {
		return err
	}
	if leaves {
		return escape
	}
	return nil
}

// rootAccessError classifies a failed os.Root call on rel by re-reading the tree rather than the
// error: a path that now leaves root was swapped for a link after confineRootPath, and that
// failure is escape. Not-found and every other failure pass through unchanged.
func rootAccessError(root *os.Root, rel string, followFinal bool, err, escape error) error {
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if leaves, checkErr := rootPathLeaves(root, rel, followFinal); checkErr == nil && leaves {
		return fmt.Errorf("%w: %w", escape, err)
	}
	return err
}
