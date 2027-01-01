package gitcmd

import (
	"os"
	"path/filepath"
	"testing"
)

// git clean without a PATH removes only below the folder it runs in.
func TestCleanStaysInItsFolder(t *testing.T) {
	t.Parallel()
	for _, flags := range []string{"-f", "-fx"} {
		t.Run(flags, func(t *testing.T) {
			t.Parallel()
			h := newApplyHarness(t)
			h.write("sub/new.txt", "below\n")
			done := h.exec("git", "-C", "sub", "clean", flags)
			if done.err != nil || done.result.Status != 0 {
				t.Fatalf("%+v %v %s", done.result, done.err, done.stderr)
			}
			if _, err := os.Lstat(filepath.Join(h.root, "sub", "new.txt")); !os.IsNotExist(err) {
				t.Fatalf("the file below was kept: %v", err)
			}
			if _, err := os.Lstat(filepath.Join(h.root, "new.txt")); err != nil {
				t.Fatalf("a file outside the folder went: %v", err)
			}
		})
	}
}

// Git removes no repository that lies in an untracked folder.
func TestCleanOfIgnoredFoldersKeepsRepositories(t *testing.T) {
	t.Parallel()
	h := newApplyHarness(t)
	h.write("new/junk.txt", "junk\n")
	h.write("new/inner/.git/HEAD", "ref: refs/heads/main\n")
	h.write("new/inner/kept.txt", "kept\n")
	if done := h.exec("git", "clean", "-fdx"); done.err != nil || done.result.Status != 0 {
		t.Fatalf("%+v %v %s", done.result, done.err, done.stderr)
	}
	if _, err := os.Lstat(filepath.Join(h.root, "new", "junk.txt")); !os.IsNotExist(err) {
		t.Fatalf("the ignored file was kept: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(h.root, "new", "inner", "kept.txt")); err != nil {
		t.Fatalf("the repository's file went: %v", err)
	}
}
