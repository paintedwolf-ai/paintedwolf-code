package workspace

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/howl/shell"
)

// Hold the image identity for the directory's lifetime. SQLite must keep
// exclusive ownership of its file descriptors. Opening and closing a second
// descriptor on POSIX could silently release the database's process locks.
func (d *Directory) observeImage(key string, info os.FileInfo) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if info == nil || !privateFile(filepath.Join(d.dir, key+".sqlite"), info) {
		return unreadable("database is not a private file")
	}
	if previous := d.images[key]; previous != nil {
		if !os.SameFile(previous, info) {
			return errReplaced
		}
		return nil
	}
	if d.images == nil {
		d.images = make(map[string]os.FileInfo)
	}
	if len(d.images) >= 4096 {
		return shell.ErrQuota
	}
	d.images[key] = info
	return nil
}

func (d *Directory) validateImages(keys []string) error {
	// Writers own their private rollback journal for the lifetime of
	// Acquire. A read-only cursor cannot outlive a new, unowned sidecar.
	d.publishMu.Lock()
	defer d.publishMu.Unlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, key := range keys {
		prior := d.images[key]
		if prior == nil {
			continue
		}
		path := filepath.Join(d.dir, key+".sqlite")
		info, err := os.Lstat(path)
		if err != nil {
			return Unreadable(err)
		}
		if !privateFile(path, info) || !os.SameFile(prior, info) {
			return errReplaced
		}
		if err := privateSidecars(path, !d.usage.writers[key]); err != nil {
			return err
		}
	}
	return nil
}

// errReplaced reports an image swapped on disk under its owner. The caller's
// authority did not change.
var errReplaced = unreadable("database file was replaced")

// sidecars reports a journal its live writer owns as busy. A journal without
// one is an unfinished write.
func (d *Directory) sidecars(key string, readonly bool) error {
	d.publishMu.Lock()
	writing := d.usage.writers[key]
	d.publishMu.Unlock()
	err := privateSidecars(filepath.Join(d.dir, key+".sqlite"), readonly)
	if err != nil && writing {
		return ErrBusy
	}
	return err
}

func privateSidecars(path string, readonly bool) error {
	for _, suffix := range enginepaths.SQLiteSidecarSuffixes() {
		slot := path + suffix
		info, err := os.Lstat(slot)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return Unreadable(err)
		}
		if readonly || suffix != "-journal" || !privateFile(slot, info) {
			return unreadable("unfinished database write")
		}
	}
	return nil
}
