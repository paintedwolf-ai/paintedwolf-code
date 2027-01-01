package layeredfs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// ErrWorkingStorageLost is working storage that is gone from a place that is still there.
var ErrWorkingStorageLost = errors.New("layeredfs: the view's working storage is gone")

// CheckWorkingStorage tells working storage that is lost from storage that is only out of reach, such as
// on a volume that is not mounted. root lies inside a folder of its volume, so that folder is there only
// while the volume is. place is that folder as it was when the storage was opened, or nil if not known.
func CheckWorkingStorage(root string, place os.FileInfo) error {
	info, err := os.Lstat(root)
	if err == nil && info.IsDir() {
		return nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: %w", ErrBackingUnavailable, err)
	}
	now, err := os.Stat(filepath.Dir(root))
	if err != nil {
		return fmt.Errorf("%w: %w", ErrBackingUnavailable, err)
	}
	if !now.IsDir() || place != nil && !os.SameFile(now, place) {
		return fmt.Errorf("%w: another folder is now at %s", ErrBackingUnavailable, filepath.Dir(root))
	}
	return fmt.Errorf("%w: %s", ErrWorkingStorageLost, root)
}

// WorkingStorage checks the view's own working storage.
func (c *Core) WorkingStorage() error { return c.backing.check() }

func (b *backingWorkspace) check() error {
	return CheckWorkingStorage(filepath.Dir(b.workDir), b.place)
}

// restoreJournal makes the journal folder again when it alone is gone, and writes the view's whole state
// to it, so that the working files keep their names. No mutation may be running.
func (c *Core) restoreJournal() error {
	if _, err := os.Lstat(c.backing.journalDir); !errors.Is(err, os.ErrNotExist) || c.backing.check() != nil {
		return nil
	}
	if err := c.backing.remakeJournalDir(); err != nil {
		return err
	}
	c.wal.close()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wal.mu.Lock()
	defer c.wal.mu.Unlock()
	c.wal.seq++
	c.wal.err = c.wal.writeSnapshot(c.state.snapshot(c.cfg.ViewID, c.wal.seq))
	return c.wal.err
}

func (b *backingWorkspace) remakeJournalDir() error {
	if err := mkdirBackingDir(b.journalDir, 0o700); err != nil {
		return err
	}
	dir, err := openDirNoFollow(b.journalDir)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.journalDirFile != nil {
		_ = b.journalDirFile.Close()
	}
	b.journalDirFile = dir
	return nil
}
