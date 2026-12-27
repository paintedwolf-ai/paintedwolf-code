package git

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/go-git/go-billy/v5"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gitrepo"
)

// The object reader sees only regular files under an already opened metadata
// directory. In particular a symlink in HEAD, refs or objects cannot reach
// outside the attached root, even if the directory is replaced during a read.
type localStore struct{ root *os.Root }
type localFile struct{ *os.File }

func openStore(path string) (localStore, error) {
	parent, err := os.OpenRoot(path)
	if err != nil {
		return localStore{}, errLocalTree
	}
	defer func() { _ = parent.Close() }()
	dot := gitrepo.WorktreeEntry(".")
	info, err := parent.Lstat(dot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return localStore{}, ErrNoLocalHistory
		}
		return localStore{}, errLocalTree
	}
	if !info.IsDir() {
		return localStore{}, ErrLocalHistoryOutsideFolder
	}
	dir, err := parent.OpenRoot(dot)
	if err != nil {
		return localStore{}, errLocalTree
	}
	return localStore{dir}, nil
}

func (s localStore) Open(name string) (billy.File, error) {
	f, err := gitrepo.OpenFileIn(s.root, name)
	if err != nil {
		if errors.Is(err, gitrepo.ErrNotAFile) {
			return nil, fs.ErrPermission
		}
		return nil, err
	}
	return localFile{f}, nil
}
func (s localStore) OpenFile(name string, flag int, _ os.FileMode) (billy.File, error) {
	if flag != os.O_RDONLY {
		return nil, fs.ErrPermission
	}
	return s.Open(name)
}

func (s localStore) ReadDir(name string) ([]os.FileInfo, error) {
	f, err := s.root.OpenFile(name, fspath.DirectoryOpenFlags, 0)
	if err != nil {
		return nil, err
	}
	entries, err := f.Readdir(16385)
	closeErr := f.Close()
	if len(entries) > 16384 {
		return nil, errLocalTree
	}
	if errors.Is(err, io.EOF) {
		err = nil
	}
	slices.SortFunc(entries, func(a, b os.FileInfo) int { return strings.Compare(a.Name(), b.Name()) })
	return entries, errors.Join(err, closeErr)
}
func (s localStore) Join(parts ...string) string               { return filepath.Join(parts...) }
func (s localStore) Root() string                              { return s.root.Name() }
func (s localStore) Stat(name string) (os.FileInfo, error)     { return s.root.Stat(name) }
func (s localStore) Lstat(name string) (os.FileInfo, error)    { return s.root.Lstat(name) }
func (localStore) Capabilities() billy.Capability              { return billy.ReadCapability | billy.SeekCapability }
func (localStore) Create(string) (billy.File, error)           { return nil, fs.ErrPermission }
func (localStore) TempFile(string, string) (billy.File, error) { return nil, fs.ErrPermission }
func (localStore) Readlink(string) (string, error)             { return "", fs.ErrPermission }
func (localStore) Chroot(string) (billy.Filesystem, error)     { return nil, fs.ErrPermission }
func (localStore) Symlink(string, string) error                { return fs.ErrPermission }
func (localStore) MkdirAll(string, os.FileMode) error          { return fs.ErrPermission }
func (localStore) Remove(string) error                         { return fs.ErrPermission }
func (localStore) Rename(string, string) error                 { return fs.ErrPermission }
func (localFile) Lock() error                                  { return fs.ErrPermission }
func (localFile) Unlock() error                                { return fs.ErrPermission }
