//go:build unix

package db

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"github.com/lycaon/lycaon/internal/enginepaths"
)

// preparePrivateStoreFiles ensures the database file exists as an owned regular
// file with private 0600 permissions before SQLite opens it or enables WAL
// mode, so SQLite derives private permissions for its -wal and -shm sidecars
// even under a permissive ambient umask (such as 0022). Any pre-existing
// sidecars are verified as owned regular files and tightened via their opened
// descriptor without following symlinks or deleting sidecars.
func preparePrivateStoreFiles(dbPath string) error {
	f, err := os.OpenFile(dbPath, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, defaultDBFileMode) // #nosec G304,G703 -- local SQLite store path
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return fmt.Errorf("prepare database file: refuse symlink %s: %w", filepath.Base(dbPath), fs.ErrPermission)
		}
		return fmt.Errorf("prepare database file: %w", err)
	}
	tightenErr := tightenOpenedOwnedRegularFile(f, filepath.Base(dbPath))
	closeErr := f.Close()
	if tightenErr != nil {
		return tightenErr
	}
	if closeErr != nil {
		return fmt.Errorf("close prepared database file: %w", closeErr)
	}
	return tightenStoreSidecarModes(dbPath, true)
}

func tightenStoreFileModes(dbPath string, strict bool) error {
	if err := tightenExistingOwnedRegularFile(dbPath, false); err != nil && strict {
		return err
	}
	return tightenStoreSidecarModes(dbPath, strict)
}

func tightenStoreSidecarModes(dbPath string, strict bool) error {
	for _, suffix := range enginepaths.SQLiteSidecarSuffixes() {
		if err := tightenExistingOwnedRegularFile(dbPath+suffix, true); err != nil && strict {
			return err
		}
	}
	return nil
}

func tightenExistingOwnedRegularFile(path string, allowMissing bool) error {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) // #nosec G304,G703 -- local SQLite store/sidecar path
	if err != nil {
		if allowMissing && os.IsNotExist(err) {
			return nil
		}
		if errors.Is(err, syscall.ELOOP) {
			return fmt.Errorf("refuse symlink store path %s: %w", filepath.Base(path), fs.ErrPermission)
		}
		return fmt.Errorf("open store path %s: %w", filepath.Base(path), err)
	}
	tightenErr := tightenOpenedOwnedRegularFile(f, filepath.Base(path))
	closeErr := f.Close()
	if tightenErr != nil {
		return tightenErr
	}
	if closeErr != nil {
		return fmt.Errorf("close store path %s: %w", filepath.Base(path), closeErr)
	}
	return nil
}

func tightenOpenedOwnedRegularFile(f *os.File, label string) error {
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat store file %s: %w", label, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("refuse non-regular store file %s: %w", label, fs.ErrPermission)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Geteuid() {
		return fmt.Errorf("refuse unowned store file %s: %w", label, fs.ErrPermission)
	}
	if stat.Nlink != 1 {
		return fmt.Errorf("refuse multiply linked store file %s: %w", label, fs.ErrPermission)
	}
	if err := f.Chmod(defaultDBFileMode); err != nil {
		return fmt.Errorf("chmod store file %s: %w", label, err)
	}
	return nil
}

// verifyPrivateStoreFiles performs a metadata-only (os.Lstat) invariant check
// while SQLite connections are live, opening and closing zero file descriptors
// so POSIX fcntl advisory locks held by the process are never released.
func verifyPrivateStoreFiles(dbPath string) error {
	if err := verifyPrivateStorePath(dbPath, false); err != nil {
		return err
	}
	for _, suffix := range enginepaths.SQLiteSidecarSuffixes() {
		if err := verifyPrivateStorePath(dbPath+suffix, true); err != nil {
			return err
		}
	}
	return nil
}

func verifyPrivateStorePath(path string, allowMissing bool) error {
	label := filepath.Base(path)
	info, err := os.Lstat(path) // #nosec G703 -- local SQLite store/sidecar path
	if err != nil {
		if allowMissing && os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("lstat store file %s: %w", label, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("refuse non-regular store file %s: %w", label, fs.ErrPermission)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Geteuid() {
		return fmt.Errorf("refuse unowned store file %s: %w", label, fs.ErrPermission)
	}
	if stat.Nlink != 1 {
		return fmt.Errorf("refuse multiply linked store file %s: %w", label, fs.ErrPermission)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("store file %s has permissive mode %04o: %w", label, info.Mode().Perm(), fs.ErrPermission)
	}
	return nil
}
