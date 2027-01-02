package workspace

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/howl/hardening"
	"github.com/lycaon/lycaon/internal/howl/shell"
)

// maxImages bounds the database files one directory keeps track of.
const maxImages = 4096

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
	if len(d.images) >= maxImages {
		return shell.Quota(hardening.BoundDatabases, maxImages)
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
		journal, err := sidecars(path)
		if err != nil {
			return err
		}
		if journal && !d.usage.writers[key] {
			// Another engine writes, or one just died. The next open tells.
			return ErrBusy
		}
	}
	return nil
}

// errReplaced reports an image swapped on disk under its holder. The caller's
// authority did not change.
var errReplaced = unreadable("database file was replaced")

// settleImage applies settleJournal to a database this engine does not write.
func (d *Directory) settleImage(ctx context.Context, key string) error {
	path := filepath.Join(d.dir, key+".sqlite")
	d.publishMu.Lock()
	journal, err := sidecars(path)
	if err != nil || !journal {
		d.publishMu.Unlock()
		return err
	}
	if d.usage.writers[key] {
		d.publishMu.Unlock()
		return ErrBusy
	}
	if d.usage.writers == nil {
		d.usage.writers = map[string]bool{}
	}
	d.usage.writers[key] = true
	d.publishMu.Unlock()
	defer func() {
		d.publishMu.Lock()
		defer d.publishMu.Unlock()
		delete(d.usage.writers, key)
		// Undoing a write can change the file's size.
		d.usage.files = nil
	}()
	return settleUnclaimed(ctx, path)
}

// settleUnclaimed applies settleJournal for a caller that does not write the
// file. Undoing a write is one itself, so a copy does not overlap it.
func settleUnclaimed(ctx context.Context, path string) error {
	journal, err := sidecars(path)
	if err != nil || !journal {
		return err
	}
	free, err := claimWrite(ctx, path)
	if err != nil {
		return err
	}
	defer free()
	return settleJournal(ctx, path)
}

// settleJournal is the one rule for a rollback journal beside a database or
// the ledger. SQLite's locks tell a live writer in any process, which is busy,
// from a write whose process died. That one is undone here, for a read-only
// request too: it restores the last committed state, no request can be served
// from the half-written one, and it is the host's repair, not a caller's write.
func settleJournal(ctx context.Context, path string) (err error) {
	journal, err := sidecars(path)
	if err != nil || !journal {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return Unreadable(err)
	}
	if !privateFile(path, info) {
		return unreadable("database is not a private file")
	}
	uri, err := ledgerURI(path, "rw")
	if err != nil {
		return Unreadable(err)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return Unreadable(err)
	}
	db.SetMaxOpenConns(1)
	defer func() { err = errors.Join(err, Unreadable(db.Close())) }()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return Unreadable(err)
	}
	// Taking the write lock undoes a journal with content. One that was only
	// created stays until a write uses it, so start one and give it up.
	_, err = tx.ExecContext(ctx, "PRAGMA user_version=1")
	if err := errors.Join(err, tx.Rollback()); err != nil {
		return Unreadable(err)
	}
	if journal, err = sidecars(path); err != nil {
		return err
	}
	if journal {
		return ErrBusy
	}
	return nil
}

// sidecars reports a rollback journal beside a database. Nothing else belongs
// there.
func sidecars(path string) (journal bool, err error) {
	for _, suffix := range enginepaths.SQLiteSidecarSuffixes() {
		slot := path + suffix
		info, err := os.Lstat(slot)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, Unreadable(err)
		}
		if suffix != "-journal" || !privateFile(slot, info) {
			return false, unreadable("unexpected file beside a database")
		}
		journal = true
	}
	return journal, nil
}

func privateSidecars(path string, readonly bool) error {
	journal, err := sidecars(path)
	if err != nil {
		return err
	}
	if journal && readonly {
		return ErrUnavailable
	}
	return nil
}
