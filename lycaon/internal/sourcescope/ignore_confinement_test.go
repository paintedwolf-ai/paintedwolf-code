package sourcescope

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDirectoryRulesAreKnownOrAnError(t *testing.T) {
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

	t.Run("every rule of a large file counts", func(t *testing.T) {
		root := t.TempDir()
		rules := "#" + strings.Repeat("a", 2<<20) + "\r\nsecret.txt\r\n"
		testutil.FailErr(t, "write .gitignore", os.WriteFile(filepath.Join(root, ".gitignore"), []byte(rules), 0o644))
		if New(root, Options{Plane: Plane{IgnoreFiles: true}}).AdmitPath("secret.txt", false) {
			t.Fatal("a rule behind a long line was lost")
		}
	})

	for _, file := range []string{".gitignore", ".ignore", ".git/info/exclude"} {
		t.Run("unreadable "+file, func(t *testing.T) {
			if os.Geteuid() == 0 {
				t.Skip("root reads every file")
			}
			root := t.TempDir()
			path := filepath.Join(root, filepath.FromSlash(file))
			testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(path), 0o755))
			testutil.FailErr(t, "write "+file, os.WriteFile(path, []byte("*.tmp\n"), 0))
			scope := New(root, Options{Plane: Plane{IgnoreFiles: true}})
			if dir, err := scope.UnreadRules("a/b"); err == nil || dir != "." {
				t.Fatalf("unread rules = %q, %v, want the root's", dir, err)
			}
		})
	}
}
