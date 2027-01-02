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
		return backingUnavailable(err)
	}
	now, err := os.Stat(filepath.Dir(root))
	if err != nil {
		return backingUnavailable(err)
	}
	if !now.IsDir() || place != nil && !os.SameFile(now, place) {
		return fmt.Errorf("%w: another folder is now at %s", ErrBackingUnavailable, filepath.Dir(root))
	}
	return fmt.Errorf("%w: %s", ErrWorkingStorageLost, root)
}

// backingUnavailable keeps the cause as text only. As an error, "no such file" about the storage would
// read as the absence of whichever file was asked for.
func backingUnavailable(cause error) error {
	return fmt.Errorf("%w: %s", ErrBackingUnavailable, cause.Error())
}

// fileError explains a failed use of one of the view's files. A view never loses a file it holds, so
// one that is missing can mean that the storage is.
func (b *backingWorkspace) fileError(err error) error {
	if errors.Is(err, os.ErrNotExist) {
		if state := b.check(); state != nil {
			return state
		}
	}
	return err
}

// openWorkingFile opens what the view holds for a file with open.
func (b *backingWorkspace) openWorkingFile(open func(dirFD int, name, path string) (*os.File, error), name, path string) (*os.File, error) {
	f, err := open(int(b.workDirFile.Fd()), name, path)
	return f, b.fileError(err)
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
