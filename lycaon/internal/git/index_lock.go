package git

import (
	"io"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/gitrepo"
)

// indexLock holds Git's own lock on a checkout's index, so no other Git changes
// it between the copy a change is prepared in and the copy that replaces it.
type indexLock struct {
	index string
	next  *os.File
}

func lockIndex(dir string) (*indexLock, error) {
	repo, ok := gitrepo.Discover(dir)
	if !ok {
		return nil, ErrNotRepository
	}
	index := filepath.Join(repo.GitDir, "index")
	mode := os.FileMode(0o644)
	if info, err := os.Stat(index); err == nil {
		mode = info.Mode().Perm()
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	next, err := os.OpenFile(index+".lock", os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return nil, err
	}
	return &indexLock{index: index, next: next}, nil
}

// copyTo writes the current index to path; a repository without one starts empty.
func (l *indexLock) copyTo(path string) error {
	return copyIndexFile(l.index, path)
}

func copyIndexFile(index, path string) error {
	current, err := os.ReadFile(index)
	if os.IsNotExist(err) {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	if err != nil {
		return err
	}
	return os.WriteFile(path, current, 0o600)
}

// replaceWith makes the index at path the checkout's index.
func (l *indexLock) replaceWith(path string) error {
	prepared, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = prepared.Close() }()
	if _, err := io.Copy(l.next, prepared); err != nil {
		return err
	}
	if err := l.next.Close(); err != nil {
		return err
	}
	if err := os.Rename(l.next.Name(), l.index); err != nil {
		return err
	}
	l.next = nil
	return nil
}

// release gives up a lock whose index was not replaced.
func (l *indexLock) release() {
	if l.next != nil {
		_ = l.next.Close()
		_ = os.Remove(l.next.Name())
	}
}
