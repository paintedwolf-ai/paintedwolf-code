package portablepython

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Every name by which the volume reaches a protected entry is protected.
func TestEveryNameOfAProtectedEntryIsProtected(t *testing.T) {
	for _, protected := range protectedPaths {
		root := t.TempDir()
		entry := filepath.Join(root, filepath.FromSlash(protected))
		testutil.FailErr(t, "make "+protected, os.MkdirAll(entry, 0o700))
		want, err := os.Stat(entry)
		testutil.FailErr(t, "stat "+protected, err)
		for _, name := range []string{protected, strings.ToUpper(protected), strings.ToLower(protected), strings.ToUpper(protected[:2]) + protected[2:], filepath.Join("other", "..", protected)} {
			path := root + string(filepath.Separator) + filepath.FromSlash(name)
			got, err := os.Stat(filepath.Clean(path))
			reached := err == nil && os.SameFile(want, got)
			for _, target := range []string{path, filepath.Join(path, "below")} {
				if ProtectedPath(root, target) != reached {
					t.Errorf("%s reaches %s: %t, protected: %t", target, protected, reached, !reached)
				}
			}
		}
	}
}
