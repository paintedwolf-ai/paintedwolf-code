package bloblifecycle

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	return removeTreePostOrder(clean, beforeRemove)
}

func removeTreePostOrder(path string, beforeRemove func(string) error) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	if info.IsDir() {
		entries, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := removeTreePostOrder(filepath.Join(path, entry.Name()), beforeRemove); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	if beforeRemove != nil {
		if err := beforeRemove(path); err != nil {
			return err
		}
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
