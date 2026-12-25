package sourcescope

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDirectoryRulesAreKnownOrAnError(t *testing.T) {
	prevMax := maxIgnoreFileBytes
	t.Cleanup(func() { maxIgnoreFileBytes = prevMax })
	maxIgnoreFileBytes = 64

	t.Run("valid ignore file loads patterns", func(t *testing.T) {
		root := t.TempDir()
		testutil.FailErr(t, "write .gitignore", os.WriteFile(filepath.Join(root, ".gitignore"), []byte("*.tmp\n"), 0o644))
		if patterns := readDirectoryRules(root, ".").patterns; len(patterns) == 0 {
			t.Fatal("readDirectoryRules returned no patterns for valid .gitignore")
		}
	})

	t.Run("symlink .gitignore ignored", func(t *testing.T) {
		outside := filepath.Join(t.TempDir(), "outside.gitignore")
		testutil.FailErr(t, "write outside ignore", os.WriteFile(outside, []byte("*.secret\n"), 0o600))
		root := t.TempDir()
		testutil.FailErr(t, "symlink .gitignore", os.Symlink(outside, filepath.Join(root, ".gitignore")))
		if patterns := readDirectoryRules(root, ".").patterns; len(patterns) != 0 {
			t.Fatalf("readDirectoryRules followed symlink .gitignore: got %d patterns", len(patterns))
		}
	})

	for name, spoil := range map[string]func(path string) error{
		"unreadable": func(path string) error { return os.Chmod(path, 0) },
		"oversized":  func(path string) error { return os.WriteFile(path, []byte(strings.Repeat("a", 128)+"\n"), 0o644) },
	} {
		for _, file := range []string{".gitignore", ".ignore", ".git/info/exclude"} {
			t.Run(name+" "+file, func(t *testing.T) {
				if name == "unreadable" && os.Geteuid() == 0 {
					t.Skip("root reads every file")
				}
				root := t.TempDir()
				path := filepath.Join(root, filepath.FromSlash(file))
				testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(path), 0o755))
				testutil.FailErr(t, "write "+file, os.WriteFile(path, []byte("*.tmp\n"), 0o644))
				testutil.FailErr(t, "spoil "+file, spoil(path))
				scope := New(root, Options{Plane: Plane{IgnoreFiles: true}})
				if dir, err := scope.UnreadRules("a/b"); err == nil || dir != "." {
					t.Fatalf("unread rules = %q, %v, want the root's", dir, err)
				}
			})
		}
	}
}
