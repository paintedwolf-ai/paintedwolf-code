package session

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
)

func approvedWriteRootCreation(path string) (*hitl.ApprovedWriteRootCreation, error) {
	info, err := os.Lstat(path)
	if err == nil && !info.IsDir() {
		return nil, fmt.Errorf("requested write root is not a directory")
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("locate parent of requested write root: %w", err)
	}
	info, err = os.Lstat(parent)
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("requested write root needs an existing parent directory")
	}
	identity, err := fspath.EntryIdentity(parent)
	if err != nil {
		return nil, fmt.Errorf("identify parent of requested write root: %w", err)
	}
	return &hitl.ApprovedWriteRootCreation{
		Path: filepath.Join(parent, filepath.Base(path)), ParentIdentity: identity,
	}, nil
}
