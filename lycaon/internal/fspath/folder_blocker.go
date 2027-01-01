package fspath

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// FolderBlocker returns the first parent of rel below root that is a file or a
// link, spelled as a prefix of rel. It is empty when each parent is a folder or
// does not exist.
func FolderBlocker(root, rel string) (string, error) {
	rel = filepath.FromSlash(rel)
	for i, char := range rel {
		if char != filepath.Separator || i == 0 {
			continue
		}
		info, err := os.Lstat(filepath.Join(root, rel[:i]))
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		if !info.IsDir() {
			return rel[:i], nil
		}
	}
	return "", nil
}
