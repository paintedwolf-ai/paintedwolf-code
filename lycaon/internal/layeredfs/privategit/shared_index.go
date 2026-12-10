package privategit

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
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
		if _, err := fseffect.Replace(fseffect.ReplaceRequest{
			Location: fseffect.PathLocation(filepath.Join(dstDir, e.Name())),
			Source:   bytes.NewReader(raw),
			Mode:     0o644,
			DirMode:  0o755,
		}); err != nil {
			return err
		}
	}
	return nil
}
