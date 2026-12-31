//go:build !darwin && !linux && !windows

package declindex

import (
	"os"
	"path/filepath"
	"strings"
)

// OpenNoFollowDirectory opens name relative to root as a directory without
// following symlinks in any path component.
func OpenNoFollowDirectory(root *os.Root, name string) (*os.File, error) {
	clean := filepath.ToSlash(filepath.Clean(name))
	if clean == "" {
		clean = "."
	}
	if clean != "." {
		current := ""
		for _, component := range strings.Split(clean, "/") {
			if component == "" || component == "." || component == ".." {
				return nil, os.ErrPermission
			}
			if current == "" {
				current = component
			} else {
				current = current + "/" + component
			}
			info, err := root.Lstat(filepath.FromSlash(current))
			if err != nil {
				return nil, err
			}
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return nil, os.ErrInvalid
			}
		}
	}
	target, err := root.Lstat(filepath.FromSlash(clean))
	if err != nil {
		return nil, err
	}
	if target.Mode()&os.ModeSymlink != 0 || !target.IsDir() {
		return nil, os.ErrInvalid
	}
	file, err := root.Open(filepath.FromSlash(clean))
	if err != nil {
		return nil, err
	}
	opened, err := file.Stat()
	if err != nil || !os.SameFile(target, opened) {
		_ = file.Close()
		if err == nil {
			err = os.ErrNotExist
		}
		return nil, err
	}
	return file, nil
}
