package bloblifecycle

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestManagedRemovalWaitsForCaptureAndRejectsOutsidePaths(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "projects", "deleted")
	testutil.FailErr(t, "create managed tree", os.MkdirAll(target, 0o700))
	release := AcquirePublication(root)
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() { close(started); done <- RemoveTree(root, target) }()
	<-started
	select {
	case err := <-done:
		release()
		t.Fatalf("cleanup passed active capture: %v", err)
	default:
	}
	_, err := os.Stat(target)
	testutil.FailErr(t, "captured directory remains", err)
	release()
	select {
	case err := <-done:
		testutil.FailErr(t, "finish deferred removal", err)
	case <-t.Context().Done():
		t.Fatal("cleanup did not finish after capture")
	}
	if err := RemoveTree(root, root); err == nil {
		t.Fatal("cleanup accepted entire data root")
	}
	if err := RemoveTree(root, t.TempDir()); err == nil {
		t.Fatal("cleanup accepted outside path")
	}
}

func TestRemoveTreeDoesNotTraverseSymlinkToOutsideFolder(t *testing.T) {
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "keep.txt")
	testutil.FailErr(t, "seed outside file", os.WriteFile(outsideFile, []byte("precious"), 0o600))

	root := t.TempDir()
	tree := filepath.Join(root, "projects", "p1")
	testutil.FailErr(t, "mkdir managed tree", os.MkdirAll(filepath.Join(tree, "nested"), 0o700))
	testutil.FailErr(t, "seed inside file", os.WriteFile(filepath.Join(tree, "nested", "a.txt"), []byte("gone"), 0o600))
	testutil.FailErr(t, "create nested symlink to outside", os.Symlink(outside, filepath.Join(tree, "nested", "escape")))

	testutil.FailErr(t, "remove tree with outside symlink", RemoveTree(root, tree))
	if _, err := os.Stat(tree); !os.IsNotExist(err) {
		t.Fatalf("managed tree still exists: %v", err)
	}
	got, err := os.ReadFile(outsideFile)
	testutil.FailErr(t, "read outside file", err)
	if string(got) != "precious" {
		t.Fatalf("outside file changed: %q", string(got))
	}
}

func TestRemoveTreeRejectsSymlinkParentAndToleratesMissing(t *testing.T) {
	outside := t.TempDir()
	victim := filepath.Join(outside, "victim")
	testutil.FailErr(t, "mkdir outside victim", os.MkdirAll(victim, 0o700))
	victimFile := filepath.Join(victim, "keep.txt")
	testutil.FailErr(t, "write victim file", os.WriteFile(victimFile, []byte("intact"), 0o600))

	root := t.TempDir()
	testutil.FailErr(t, "symlink parent", os.Symlink(outside, filepath.Join(root, "projects")))

	if err := RemoveTree(root, filepath.Join(root, "projects", "victim")); err == nil {
		t.Fatal("RemoveTree traversed symlinked parent")
	}
	got, err := os.ReadFile(victimFile)
	testutil.FailErr(t, "read victim file", err)
	if string(got) != "intact" {
		t.Fatalf("victim file changed: %q", string(got))
	}

	testutil.FailErr(t, "remove missing path", RemoveTree(root, filepath.Join(root, "does-not-exist")))

	missingRoot := filepath.Join(t.TempDir(), "missing-root")
	testutil.FailErr(t, "remove under missing data root", RemoveTree(missingRoot, filepath.Join(missingRoot, "child")))

	notDirRoot := filepath.Join(t.TempDir(), "not-a-dir")
	testutil.FailErr(t, "write file root", os.WriteFile(notDirRoot, []byte("x"), 0o600))
	if err := RemoveTree(notDirRoot, filepath.Join(notDirRoot, "child")); err == nil {
		t.Fatal("RemoveTree accepted regular file as data root")
	}
}

func TestRemoveTreeCleansIndependentSafeSiblingsWhenOneEntryFails(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "drafts", "proj-1.paintedwolf-promote-removal")
	blocked := filepath.Join(target, "01-blocked", "locked.txt")
	siblingFile := filepath.Join(target, "02-safe.txt")
	siblingDirFile := filepath.Join(target, "03-safe-dir", "nested.txt")
	for _, path := range []string{blocked, siblingFile, siblingDirFile} {
		testutil.FailErr(t, "mkdir "+path, os.MkdirAll(filepath.Dir(path), 0o700))
		testutil.FailErr(t, "write "+path, os.WriteFile(path, []byte("x"), 0o600))
	}
	errInjected := errors.New("entry locked")
	err := RemoveTreeWithHook(root, target, func(path string) error {
		switch path {
		case blocked:
			return errInjected
		case siblingFile:
			// An entry that vanishes meanwhile must not hide the failure above.
			return os.Remove(path)
		}
		return nil
	})
	if !errors.Is(err, errInjected) {
		t.Fatalf("RemoveTreeWithHook error = %v want %v", err, errInjected)
	}
	if _, statErr := os.Lstat(blocked); statErr != nil {
		t.Fatalf("blocked entry should remain: %v", statErr)
	}
	for _, safe := range []string{siblingFile, filepath.Dir(siblingDirFile)} {
		if _, statErr := os.Lstat(safe); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("independent safe sibling %s survived: %v", safe, statErr)
		}
	}
}
