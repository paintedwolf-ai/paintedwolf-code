package privategit

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
)

// rootEscapeFixture is a root holding one regular file and a directory, plus links whose targets
// leave it.
func rootEscapeFixture(t *testing.T) (dir string, outsideFile string) {
	t.Helper()
	outsideDir := t.TempDir()
	outsideFile = filepath.Join(outsideDir, "secret.txt")
	testutil.FailErr(t, "write outside", os.WriteFile(outsideFile, []byte("secret\n"), 0o600))
	dir = t.TempDir()
	testutil.FailErr(t, "mkdir sub", os.MkdirAll(filepath.Join(dir, "sub"), 0o755))
	testutil.FailErr(t, "write inside", os.WriteFile(filepath.Join(dir, "sub", "inside.txt"), []byte("inside\n"), 0o644))
	testutil.FailErr(t, "link dir", os.Symlink(outsideDir, filepath.Join(dir, "dir-link")))
	testutil.FailErr(t, "link leaf", os.Symlink(outsideFile, filepath.Join(dir, "sub", "leaf-link")))
	return dir, outsideFile
}

func TestRootReadsMapEscapesStructurally(t *testing.T) {
	dir, outsideFile := rootEscapeFixture(t)
	root, err := os.OpenRoot(dir)
	testutil.FailErr(t, "open root", err)
	defer func() { _ = root.Close() }()
	lower := &gitAwareLowerProvider{trunkDir: dir}

	escapes := map[string]string{
		"parent":        "../" + filepath.Base(dir) + "/sub/inside.txt",
		"absolute":      outsideFile,
		"link ancestor": "dir-link/secret.txt",
		"link leaf":     "sub/leaf-link",
	}
	for name, rel := range escapes {
		t.Run(name, func(t *testing.T) {
			if _, _, err := readBoundedRegularFromRoot(root, filepath.FromSlash(rel), 0); !errors.Is(err, ErrUnauthorizedGitTarget) {
				t.Fatalf("readBoundedRegularFromRoot(%q) err = %v, want ErrUnauthorizedGitTarget", rel, err)
			}
			if _, _, err := lower.OpenRead(rel); !errors.Is(err, layeredfs.ErrSymlinkEscape) {
				t.Fatalf("OpenRead(%q) err = %v, want ErrSymlinkEscape", rel, err)
			}
		})
	}

	t.Run("missing file is not found", func(t *testing.T) {
		rel := "sub/missing.txt"
		_, _, err := readBoundedRegularFromRoot(root, filepath.FromSlash(rel), 0)
		if !errors.Is(err, fs.ErrNotExist) || errors.Is(err, layeredfs.ErrPathEscape) {
			t.Fatalf("readBoundedRegularFromRoot(%q) err = %v, want not-found only", rel, err)
		}
		for _, call := range []func() error{
			func() error { _, err := lower.Lstat(rel); return err },
			func() error { _, _, err := lower.OpenRead(rel); return err },
			func() error { _, err := lower.ReadDir("sub/missing"); return err },
			func() error { _, err := lower.Readlink(rel); return err },
		} {
			if err := call(); !errors.Is(err, fs.ErrNotExist) || errors.Is(err, layeredfs.ErrSymlinkEscape) {
				t.Fatalf("lower call err = %v, want not-found only", err)
			}
		}
	})

	t.Run("file used as a directory is not a directory", func(t *testing.T) {
		rel := "sub/inside.txt/child"
		if _, _, err := readBoundedRegularFromRoot(root, filepath.FromSlash(rel), 0); !errors.Is(err, syscall.ENOTDIR) || errors.Is(err, ErrUnauthorizedGitTarget) {
			t.Fatalf("readBoundedRegularFromRoot(%q) err = %v, want not-a-directory only", rel, err)
		}
		for _, call := range []func() error{
			func() error { _, err := lower.Lstat(rel); return err },
			func() error { _, _, err := lower.OpenRead(rel); return err },
		} {
			if err := call(); !errors.Is(err, syscall.ENOTDIR) || errors.Is(err, layeredfs.ErrSymlinkEscape) {
				t.Fatalf("lower call err = %v, want not-a-directory only", err)
			}
		}
	})

	t.Run("classification reads the tree not the error", func(t *testing.T) {
		escapeWording := errors.New("path escapes from parent")
		opaque := errors.New("opaque failure")
		if got := rootAccessError(root, "sub/inside.txt", true, escapeWording, layeredfs.ErrSymlinkEscape); !errors.Is(got, escapeWording) || errors.Is(got, layeredfs.ErrSymlinkEscape) {
			t.Fatalf("contained path classified as %v, want the failure unchanged", got)
		}
		if got := rootAccessError(root, "dir-link/secret.txt", false, opaque, layeredfs.ErrSymlinkEscape); !errors.Is(got, layeredfs.ErrSymlinkEscape) {
			t.Fatalf("link ancestor classified as %v, want ErrSymlinkEscape", got)
		}
		if got := rootAccessError(root, "sub/leaf-link", true, opaque, layeredfs.ErrSymlinkEscape); !errors.Is(got, layeredfs.ErrSymlinkEscape) {
			t.Fatalf("followed link leaf classified as %v, want ErrSymlinkEscape", got)
		}
		if got := rootAccessError(root, "sub/leaf-link", false, opaque, layeredfs.ErrSymlinkEscape); !errors.Is(got, opaque) || errors.Is(got, layeredfs.ErrSymlinkEscape) {
			t.Fatalf("unfollowed link leaf classified as %v, want the failure unchanged", got)
		}
	})
}
