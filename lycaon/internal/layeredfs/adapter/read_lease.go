package adapter

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// readLease lets a capture read entries whose mode shuts out their owner, so one of them does not
// keep the rest of a worker's changes from being saved. It gives every mode back when it closes.
type readLease struct {
	root   *os.Root
	opened []openedMode
}

type openedMode struct {
	rel  string
	info fs.FileInfo
	lent fs.FileMode
}

// open makes one entry readable. info is its state before any change made here. A nil lease leaves
// the tree as it is.
func (l *readLease) open(rel string, info fs.FileInfo) error {
	need := fs.FileMode(0o400)
	if info.IsDir() {
		need = 0o500
	}
	perm := info.Mode().Perm()
	if l == nil || perm&need == need || !info.IsDir() && !info.Mode().IsRegular() {
		return nil
	}
	// The root keeps a name replaced by a link from reaching anything outside the tree.
	rel = filepath.FromSlash(rel)
	if err := l.root.Chmod(rel, perm|need); err != nil {
		return err
	}
	l.opened = append(l.opened, openedMode{rel: rel, info: info, lent: perm | need})
	return nil
}

// close gives the modes back, except where the entry was removed, replaced or given another mode.
func (l *readLease) close() error {
	if l == nil {
		return nil
	}
	var errs []error
	for i := len(l.opened) - 1; i >= 0; i-- {
		o := l.opened[i]
		now, err := l.root.Lstat(o.rel)
		if err != nil || !os.SameFile(o.info, now) || now.Mode().Perm() != o.lent {
			continue
		}
		errs = append(errs, l.root.Chmod(o.rel, o.info.Mode().Perm()))
	}
	return errors.Join(append(errs, l.root.Close())...)
}
