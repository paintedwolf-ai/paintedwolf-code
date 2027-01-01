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
	folders := &ForDevice(root).Folders
	folders.RLock()
	released := false
	releaseOnce := func() {
		if !released {
			released = true
			folders.RUnlock()
		}
	}
	defer releaseOnce()

	done := make(chan error, 1)
	go func() { done <- RemoveTree(root, target) }()

	// Wait until RemoveTree is genuinely queued on the folder lock
	// (blocking new TryRLock acquisitions) or finishes early.
	testutil.WaitFor(t, "removal waiting for the folder lock", func() bool {
		if len(done) > 0 {
			return true
		}
		if folders.TryRLock() {
			folders.RUnlock()
			return false
		}
		return true
	})
	select {
	case err := <-done:
		t.Fatalf("cleanup passed active capture: %v", err)
	default:
	}
	if folders.TryRLock() {
		folders.RUnlock()
		t.Fatal("expected RemoveTree to hold pending writer contention on the folder lock")
	}
	_, err := os.Stat(target)
	testutil.FailErr(t, "captured directory remains", err)
	if publication := ForDevice(root); publication.TryRLock() {
		publication.RUnlock()
	} else {
		t.Fatal("a waiting removal keeps a publication out")
	}

	releaseOnce()
	err = testutil.Receive(t, "finish deferred removal", done)
	testutil.FailErr(t, "finish deferred removal", err)
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removed target still exists: %v", err)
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

func TestRemoveTreeRemovesEverythingBesideAnEntryItCannotRemove(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "drafts", "removal")
	locked := filepath.Join(target, "locked")
	for _, name := range []string{"a.txt", "folder/nested.txt", "locked/kept.txt", "z.txt"} {
		path := filepath.Join(target, name)
		testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(path), 0o700))
		testutil.FailErr(t, "write "+name, os.WriteFile(path, []byte(name), 0o600))
	}
	testutil.FailErr(t, "lock folder", os.Chmod(locked, 0o300))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })

	if err := RemoveTree(root, target); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("RemoveTree error = %v want permission denied", err)
	}
	entries, err := os.ReadDir(target)
	testutil.FailErr(t, "read target", err)
	if len(entries) != 1 || entries[0].Name() != "locked" {
		t.Fatalf("remaining entries = %v want only the locked folder", entries)
	}

	testutil.FailErr(t, "unlock folder", os.Chmod(locked, 0o700))
	testutil.FailErr(t, "remove the rest", RemoveTree(root, target))
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("target remains: %v", err)
	}
}
