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

func TestRemoveTreeCleansIndependentSafeSiblingsWhenOneEntryFails(t *testing.T) {
	t.Run("hook failure on one entry still cleans safe siblings", func(t *testing.T) {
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
			if path == blocked {
				return errInjected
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
	})

	t.Run("filesystem permission failure on one subtree still cleans safe siblings", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses directory write permissions")
		}
		root := t.TempDir()
		target := filepath.Join(root, "drafts", "proj-2")
		blockedDir := filepath.Join(target, "01-readonly")
		blockedFile := filepath.Join(blockedDir, "keep.txt")
		siblingFile := filepath.Join(target, "02-safe.txt")
		siblingDir := filepath.Join(target, "03-safe-dir")
		testutil.FailErr(t, "mkdir blocked", os.MkdirAll(blockedDir, 0o700))
		testutil.FailErr(t, "write blocked", os.WriteFile(blockedFile, []byte("keep"), 0o600))
		testutil.FailErr(t, "write safe file", os.WriteFile(siblingFile, []byte("safe"), 0o600))
		testutil.FailErr(t, "mkdir safe dir", os.MkdirAll(siblingDir, 0o700))
		testutil.FailErr(t, "write nested", os.WriteFile(filepath.Join(siblingDir, "nested.txt"), []byte("safe"), 0o600))
		testutil.FailErr(t, "chmod readonly", os.Chmod(blockedDir, 0o500))
		t.Cleanup(func() { _ = os.Chmod(blockedDir, 0o700) })

		err := RemoveTree(root, target)
		if err == nil {
			t.Fatal("RemoveTree succeeded despite unwritable subtree")
		}
		if _, statErr := os.Lstat(blockedFile); statErr != nil {
			t.Fatalf("blocked entry missing: %v", statErr)
		}
		for _, safe := range []string{siblingFile, siblingDir} {
			if _, statErr := os.Lstat(safe); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("independent safe sibling %s survived: %v", safe, statErr)
			}
		}
	})
}
