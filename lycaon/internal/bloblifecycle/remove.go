package bloblifecycle

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
)

// RemoveTree releases managed files only after all archive readers finish.
// Database deletion commits before the lifecycle lock is acquired.
func RemoveTree(dataDir, path string) error {
	return RemoveTreeWithHook(dataDir, path, nil)
}

// RemoveTreeWithHook removes a managed tree while optionally invoking
// beforeRemove prior to each individual entry deletion (children before parent).
func RemoveTreeWithHook(dataDir, path string, beforeRemove func(string) error) error {
	root := filepath.Clean(dataDir)
	clean := filepath.Clean(path)
	rel, err := filepath.Rel(root, clean)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return fmt.Errorf("managed cleanup path is outside the data directory")
	}
	lifecycle := ForDevice(dataDir)
	lifecycle.Lock()
	defer lifecycle.Unlock()

	heldRoot, err := os.OpenRoot(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer func() { _ = heldRoot.Close() }()

	if _, err := heldRoot.Lstat(rel); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	expected, err := fspath.EntryIdentity(filepath.Join(root, rel))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	removal := fseffect.TreeRemoval{ContinuePastFailures: true, BeforeEntry: beforeRemove}
	if err := removal.Remove(fseffect.Location{Root: root, Rel: rel}, expected); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return nil
}
