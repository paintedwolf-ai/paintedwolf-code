package privategit

import (
	"os"
	"path/filepath"
	"strings"
)

// CopySharedIndexes copies a split index's shared index files, which Git keeps beside the index as
// sharedindex.<hash>. Without them the copied index cannot be read.
func CopySharedIndexes(gitDir, dstDir string) error {
	entries, err := os.ReadDir(gitDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasPrefix(e.Name(), "sharedindex.") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(gitDir, e.Name()))
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dstDir, e.Name()), raw, 0o644); err != nil {
			return err
		}
	}
	return nil
}
