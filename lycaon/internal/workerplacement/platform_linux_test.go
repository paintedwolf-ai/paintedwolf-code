//go:build linux

package workerplacement

import (
	"os"
	"path/filepath"
	"testing"
)

func assertExcluded(t *testing.T, dir string) {
	t.Helper()
	for _, name := range []string{"CACHEDIR.TAG", ".trackerignore"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
}
