package sourcescope

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDirectoryPatternsRejectsSymlinkAndOversizedIgnoreFiles(t *testing.T) {
	prevMax := maxIgnoreFileBytes
	t.Cleanup(func() { maxIgnoreFileBytes = prevMax })
	maxIgnoreFileBytes = 64

	t.Run("valid ignore file loads patterns", func(t *testing.T) {
		root := t.TempDir()
		testutil.FailErr(t, "write .gitignore", os.WriteFile(filepath.Join(root, ".gitignore"), []byte("*.tmp\n"), 0o644))
		if patterns, _ := directoryPatterns(root, ".", nil); len(patterns) == 0 {
			t.Fatal("directoryPatterns returned no patterns for valid .gitignore")
		}
	})

	t.Run("symlink .gitignore ignored", func(t *testing.T) {
		outside := filepath.Join(t.TempDir(), "outside.gitignore")
		testutil.FailErr(t, "write outside ignore", os.WriteFile(outside, []byte("*.secret\n"), 0o600))
		root := t.TempDir()
		testutil.FailErr(t, "symlink .gitignore", os.Symlink(outside, filepath.Join(root, ".gitignore")))
		if patterns, _ := directoryPatterns(root, ".", nil); len(patterns) != 0 {
			t.Fatalf("directoryPatterns followed symlink .gitignore: got %d patterns", len(patterns))
		}
	})

	t.Run("oversized .gitignore ignored", func(t *testing.T) {
		root := t.TempDir()
		testutil.FailErr(t, "write oversized .gitignore", os.WriteFile(filepath.Join(root, ".gitignore"), []byte(strings.Repeat("a", 128)+"\n"), 0o644))
		if patterns, _ := directoryPatterns(root, ".", nil); len(patterns) != 0 {
			t.Fatalf("directoryPatterns loaded oversized .gitignore: got %d patterns", len(patterns))
		}
	})
}
