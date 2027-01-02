//go:build !unix

package fseffect

import (
	"os"
	"path/filepath"
)

// RemoveRootEntry unlinks a file or removes an empty directory inside root,
// checking entry type before removing on non-Unix platforms.
func RemoveRootEntry(root *os.Root, rel string, dirOnly bool) error {
	if rel == "." {
		if dirOnly {
			return ErrRootInvalid
		}
		return ErrRootIsDir
	}
	relOS := filepath.FromSlash(rel)
	info, err := root.Lstat(relOS)
	if err != nil {
		return err
	}
	if dirOnly && !info.IsDir() {
		return ErrRootNotDir
	}
	if !dirOnly && info.IsDir() {
		return ErrRootIsDir
	}
	return root.Remove(relOS)
}
