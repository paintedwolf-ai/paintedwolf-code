package gitrepo

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/lycaon/lycaon/internal/fseffect"
)

// Limits for reading a repository's own files whole.
const (
	// MaxRefBytes covers HEAD, one ref, and the pointer files.
	MaxRefBytes = 8 << 10
	// MaxConfigBytes covers configuration, alternates, exclusions and the
	// files a bisect session keeps.
	MaxConfigBytes = 8 << 20
)

var (
	// ErrNotAFile means something other than an ordinary file has the name.
	ErrNotAFile = errors.New("not an ordinary file")
	// ErrFileTooLarge means a repository file exceeds what its reader accepts.
	ErrFileTooLarge = errors.New("repository file is too large")
)

// File is the path of a file in a repository or its work tree. Anyone who can
// write to the project decides what lies there, so it is opened only here: a
// pipe or a device is refused without waiting for it.
type File string

// Read returns the whole file, following links as Git does.
func (f File) Read(limit int64) ([]byte, error) {
	file, err := f.Open()
	if err != nil {
		return nil, err
	}
	return readWithin(file, limit)
}

// Open opens the file for reading, following links as Git does.
func (f File) Open() (*os.File, error) {
	// #nosec G304 -- the opened handle is checked before anything is read.
	return ordinary(os.OpenFile(string(f), fileOpenFlags, 0))
}

// ReadFileIn is File.Read for a name below an opened folder. It follows links
// that stay inside; a caller that allows none checks the name first.
func ReadFileIn(root *os.Root, name string, limit int64) ([]byte, error) {
	file, err := OpenFileIn(root, name)
	if err != nil {
		return nil, err
	}
	return readWithin(file, limit)
}

// OpenFileIn is File.Open for a name below an opened folder. It follows links
// that stay inside; a caller that allows none checks the name first.
func OpenFileIn(root *os.Root, name string) (*os.File, error) {
	return ordinary(root.OpenFile(name, fileOpenFlags, 0))
}

// OpenDirectFileIn opens only a direct entry of root. Neither a path nor a
// link to another entry can substitute for the named file.
func OpenDirectFileIn(root *os.Root, name string) (*os.File, error) {
	file, err := fseffect.OpenReadChild(root, name)
	if errors.Is(err, fseffect.ErrSymlink) || errors.Is(err, fseffect.ErrInvalidPath) {
		return nil, fmt.Errorf("%w: %w", ErrNotAFile, err)
	}
	return ordinary(file, err)
}

func ordinary(file *os.File, err error) (*os.File, error) {
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("%s: %w", file.Name(), ErrNotAFile)
	}
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

// readWithin reads and closes the file.
func readWithin(file *os.File, limit int64) ([]byte, error) {
	defer func() { _ = file.Close() }()
	raw, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("%s: %w", file.Name(), ErrFileTooLarge)
	}
	return raw, nil
}
