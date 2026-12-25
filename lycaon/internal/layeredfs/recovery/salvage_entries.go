package recovery

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/lycaon/lycaon/internal/fileclone"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fssync"
)

// salvagedEntry is one entry a quarantine is to hold: where it is now and its place in the quarantine.
type salvagedEntry struct {
	src, rel string
	info     fs.FileInfo
	// link is the target of a link that only a checkpoint's manifest has.
	link string
	// hostLog marks the view's operation log. Releasing the view still writes it, so it is kept but does
	// not make a record differ.
	hostLog bool
}

func (e salvagedEntry) linkTarget() (string, error) {
	if e.link != "" {
		return e.link, nil
	}
	return os.Readlink(e.src)
}

// listTree lists every entry of a tree, placed under prefix. It fails on any entry it cannot read,
// so a tree is never taken as kept while a part of it was not seen.
func listTree(tree, prefix string) ([]salvagedEntry, error) {
	var out []salvagedEntry
	err := filepath.WalkDir(tree, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(tree, path)
		if err != nil {
			return err
		}
		// A directory the worker closed must still open.
		if mode := info.Mode().Perm(); info.IsDir() && mode&0o700 != 0o700 {
			if err := os.Chmod(path, mode|0o700); err != nil {
				return err
			}
		}
		out = append(out, salvagedEntry{src: path, rel: filepath.Join(prefix, rel), info: info})
		return nil
	})
	return out, err
}

// recordHolds reports that a record already names every listed path and keeps every listed entry as it
// is now. A deleted path has no entry, so a record that keeps a file deleted since holds that path too.
func recordHolds(rec InterruptedWorkingRecord, work salvagedWork) (bool, error) {
	if work.unknownScope && !rec.UnknownScope {
		return false, nil
	}
	for _, path := range work.paths {
		if !rec.UnknownScope && !slices.Contains(rec.AffectedPaths, path) {
			return false, nil
		}
	}
	for _, entry := range work.entries {
		if entry.hostLog {
			continue
		}
		same, err := sameEntry(entry, filepath.Join(rec.QuarantineDir, entry.rel))
		if err != nil || !same {
			return false, err
		}
	}
	return true, nil
}

func sameEntry(entry salvagedEntry, kept string) (bool, error) {
	info, err := os.Lstat(kept)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	switch {
	case entry.info.IsDir():
		return info.IsDir(), nil
	case entry.info.Mode()&fs.ModeSymlink != 0:
		if info.Mode()&fs.ModeSymlink == 0 {
			return false, nil
		}
		was, wasErr := os.Readlink(kept)
		is, isErr := entry.linkTarget()
		return was == is, errors.Join(wasErr, isErr)
	case entry.info.Mode().IsRegular():
		if os.SameFile(entry.info, info) {
			return true, nil
		}
		if info.Mode() != entry.info.Mode() || info.Size() != entry.info.Size() {
			return false, nil
		}
		return sameContent(entry.src, kept)
	default:
		return true, nil
	}
}

// openClosedFile opens a file for reading even if its mode forbids that. The returned close puts the
// mode back.
func openClosedFile(path string) (file *os.File, closeFile func() error, err error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	restore := func() error { return nil }
	if mode := info.Mode().Perm(); mode&0o400 == 0 {
		if err := os.Chmod(path, mode|0o400); err != nil {
			return nil, nil, err
		}
		restore = func() error { return os.Chmod(path, mode) }
	}
	file, err = os.Open(path)
	if err != nil {
		return nil, nil, errors.Join(err, restore())
	}
	return file, func() error { return errors.Join(file.Close(), restore()) }, nil
}

func sameContent(a, b string) (same bool, err error) {
	first, closeFirst, err := openClosedFile(a)
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, closeFirst()) }()
	second, closeSecond, err := openClosedFile(b)
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, closeSecond()) }()
	left, right := make([]byte, 64<<10), make([]byte, 64<<10)
	for {
		n, errA := io.ReadFull(first, left)
		m, errB := io.ReadFull(second, right)
		if !bytes.Equal(left[:n], right[:m]) {
			return false, nil
		}
		endA := errors.Is(errA, io.EOF) || errors.Is(errA, io.ErrUnexpectedEOF)
		endB := errors.Is(errB, io.EOF) || errors.Is(errB, io.ErrUnexpectedEOF)
		if endA && endB {
			return true, nil
		}
		if err := errors.Join(errA, errB); err != nil {
			return false, err
		}
	}
}

// retainEntries fills a staging directory and returns the size of what it holds.
func retainEntries(c *Coordinator, staging string, work salvagedWork) (int64, error) {
	var total int64
	for _, entry := range work.entries {
		written, err := retainEntry(c, staging, entry, work.removedNext)
		total += written
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

func retainEntry(c *Coordinator, staging string, entry salvagedEntry, removedNext bool) (int64, error) {
	dst := filepath.Join(staging, entry.rel)
	if entry.info.IsDir() {
		return 0, os.MkdirAll(dst, 0o700)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return 0, err
	}
	switch {
	case entry.info.Mode()&fs.ModeSymlink != 0:
		link, err := entry.linkTarget()
		if err != nil {
			return 0, err
		}
		return 0, fseffect.Link(fseffect.LinkRequest{Location: fseffect.Location{Root: staging, Rel: entry.rel}, Target: link})
	case entry.info.Mode().IsRegular():
		if removedNext {
			linked, err := linkEntry(c, staging, entry)
			if err != nil || linked {
				return entry.info.Size(), err
			}
		}
		return copyEntry(c, dst, entry)
	default:
		// A special file has no bytes of its own.
		return 0, nil
	}
}

// linkEntry keeps the mode, needs no read permission and costs no file data, so a worker that filled
// the disk can still be canceled. It reports false on a volume where a link cannot exist.
func linkEntry(c *Coordinator, staging string, entry salvagedEntry) (bool, error) {
	err := injectFault(c, PhaseRelease, "link_changed_file")
	if err == nil {
		err = fseffect.LinkIntoStaging(fseffect.PathLocation(entry.src), fseffect.Location{Root: staging, Rel: entry.rel})
	}
	if err != nil && (fseffect.HardLinkUnavailable(err) || errors.Is(err, syscall.EMLINK)) {
		return false, nil
	}
	return err == nil, err
}

// copyEntry gives the kept file content of its own, as a clone where the volume has one. It fails
// honestly when the bytes do not fit.
func copyEntry(c *Coordinator, dst string, entry salvagedEntry) (written int64, err error) {
	if err := injectFault(c, PhaseRelease, "copy_changed_file"); err != nil {
		return 0, err
	}
	mode := entry.info.Mode().Perm()
	// A file closed for reading takes the copy, which opens it for as long as it reads.
	if mode&0o400 != 0 {
		cloned, err := fileclone.Clone(entry.src, dst)
		if err != nil {
			return 0, err
		}
		if cloned {
			return entry.info.Size(), errors.Join(syncFile(dst), os.Chmod(dst, mode))
		}
	}
	written, err = copyWorkingFile(entry.src, dst)
	if err != nil {
		return written, err
	}
	return written, os.Chmod(dst, mode)
}

func syncFile(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(fssync.File(file), file.Close())
}
