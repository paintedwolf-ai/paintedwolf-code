//go:build !unix

package db

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/enginepaths"
)

func preparePrivateStoreFiles(dbPath string) error {
	if info, err := os.Lstat(dbPath); err == nil { // #nosec G703 -- local SQLite store path
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("refuse non-regular store file %s: %w", filepath.Base(dbPath), fs.ErrPermission)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("inspect database file: %w", err)
	}
	f, err := os.OpenFile(dbPath, os.O_CREATE|os.O_RDWR, defaultDBFileMode) // #nosec G304,G703 -- local SQLite store path
	if err != nil {
		return fmt.Errorf("prepare database file: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close prepared database file: %w", err)
	}
	return tightenStoreFileModes(dbPath, true)
}

func tightenStoreFileModes(dbPath string, strict bool) error {
	if err := tightenRegularFileNonUnix(dbPath, false); err != nil && strict {
		return err
	}
	for _, suffix := range enginepaths.SQLiteSidecarSuffixes() {
		if err := tightenRegularFileNonUnix(dbPath+suffix, true); err != nil && strict {
			return err
		}
	}
	return nil
}

func tightenRegularFileNonUnix(path string, allowMissing bool) error {
	info, err := os.Lstat(path) // #nosec G703 -- local SQLite store/sidecar path
	if err != nil {
		if allowMissing && os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("inspect store file %s: %w", filepath.Base(path), err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("refuse non-regular store file %s: %w", filepath.Base(path), fs.ErrPermission)
	}
	if err := os.Chmod(path, defaultDBFileMode); err != nil { // #nosec G703 -- local SQLite store/sidecar path
		return fmt.Errorf("chmod store file %s: %w", filepath.Base(path), err)
	}
	return nil
}

// verifyPrivateStoreFiles performs a metadata-only (os.Lstat) invariant check
// while SQLite connections are live.
func verifyPrivateStoreFiles(dbPath string) error {
	if err := verifyRegularFileNonUnix(dbPath, false); err != nil {
		return err
	}
	for _, suffix := range enginepaths.SQLiteSidecarSuffixes() {
		if err := verifyRegularFileNonUnix(dbPath+suffix, true); err != nil {
			return err
		}
	}
	return nil
}

func verifyRegularFileNonUnix(path string, allowMissing bool) error {
	info, err := os.Lstat(path) // #nosec G703 -- local SQLite store/sidecar path
	if err != nil {
		if allowMissing && os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("lstat store file %s: %w", filepath.Base(path), err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("refuse non-regular store file %s: %w", filepath.Base(path), fs.ErrPermission)
	}
	return nil
}
