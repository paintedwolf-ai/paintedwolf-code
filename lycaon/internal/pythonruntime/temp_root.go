package pythonruntime

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
)

// tempRoot reads its folder freely and alters it only through alter, open and
// tempFile.alter, which record that something changed.
type tempRoot struct {
	dir     *os.Root
	changed atomic.Bool
}

func (r *tempRoot) Close() error                         { return r.dir.Close() }
func (r *tempRoot) Stat(rel string) (fs.FileInfo, error) { return r.dir.Stat(rel) }
func (r *tempRoot) Lstat(rel string) (fs.FileInfo, error) {
	return r.dir.Lstat(rel)
}
func (r *tempRoot) Readlink(rel string) (string, error) { return r.dir.Readlink(rel) }

func (r *tempRoot) alter(op func(*os.Root) error) error {
	err := op(r.dir)
	if err == nil {
		r.changed.Store(true)
	}
	return err
}

func (r *tempRoot) open(rel string, flag int, perm fs.FileMode) (*tempFile, error) {
	rel = filepath.FromSlash(rel)
	creates := flag&os.O_CREATE != 0
	first := flag
	if creates {
		first |= os.O_EXCL
	}
	f, err := r.dir.OpenFile(rel, first, perm)
	if first != flag && errors.Is(err, fs.ErrExist) {
		// Without O_CREATE this open cannot create, whatever other programs do meanwhile.
		f, err = r.dir.OpenFile(rel, flag&^os.O_CREATE, perm)
		creates = errors.Is(err, fs.ErrNotExist)
		if creates {
			// A link to a missing file exists itself, and opening it creates the file.
			f, err = r.dir.OpenFile(rel, flag, perm)
		}
	}
	if err != nil {
		return nil, err
	}
	if first != flag && !creates {
		// Asking to create an existing folder is refused, as open(2) does.
		if info, err := f.Stat(); err != nil || info.IsDir() {
			_ = f.Close()
			if err == nil {
				err = &fs.PathError{Op: "open", Path: rel, Err: syscall.EISDIR}
			}
			return nil, err
		}
	}
	if creates {
		r.changed.Store(true)
	}
	return &tempFile{tempReader: f, file: f, changed: &r.changed}, nil
}

type tempReader interface {
	io.ReadSeekCloser
	io.ReaderAt
	Stat() (fs.FileInfo, error)
	ReadDir(n int) ([]fs.DirEntry, error)
	Sync() error
}

type tempFile struct {
	tempReader
	file    *os.File
	changed *atomic.Bool
}

// alter records a change also when op failed after a part of it was written.
func (f *tempFile) alter(op func(*os.File) (int, error)) (int, error) {
	n, err := op(f.file)
	if n > 0 || err == nil {
		f.changed.Store(true)
	}
	return n, err
}
