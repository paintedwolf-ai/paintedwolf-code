package workspace

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/enginepaths"
)

// Hold the image identity for the directory's lifetime. SQLite must keep
// exclusive ownership of its file descriptors. Opening and closing a second
// descriptor on POSIX could silently release the database's process locks.
func (d *Directory) observeImage(key string, info os.FileInfo) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if info == nil || !privateFile(filepath.Join(d.dir, key+".sqlite"), info) {
		return ErrUnavailable
	}
	if previous := d.images[key]; previous != nil {
		if !os.SameFile(previous, info) {
			return ErrStale
		}
		return nil
	}
	if d.images == nil {
		d.images = make(map[string]os.FileInfo)
	}
	if len(d.images) >= 4096 {
		return ErrUnavailable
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
		if err != nil || !privateFile(path, info) || !os.SameFile(prior, info) || privateSidecars(path, !d.usage.writers[key]) != nil {
			return ErrStale
		}
	}
	return nil
}

func privateSidecars(path string, readonly bool) error {
	for _, suffix := range enginepaths.SQLiteSidecarSuffixes() {
		slot := path + suffix
		info, err := os.Lstat(slot)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || readonly || suffix != "-journal" || !privateFile(slot, info) {
			return ErrUnavailable
		}
	}
	return nil
}
