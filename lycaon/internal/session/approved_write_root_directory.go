package session

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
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

// approvedCreationsForSubject binds each missing Create entry of s (shallowest
// first) to the reviewed parent identity of the shallowest missing ancestor.
func approvedCreationsForSubject(s pathgrant.Subject) ([]hitl.ApprovedWriteRootCreation, error) {
	if len(s.Create) == 0 {
		return nil, nil
	}
	shallowest := s.Create[0]
	parent, err := filepath.EvalSymlinks(filepath.Dir(shallowest))
	if err != nil {
		return nil, fmt.Errorf("locate parent of %s: %w", shallowest, err)
	}
	info, err := os.Lstat(parent)
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("missing existing parent directory for %s", shallowest)
	}
	parentID, err := fspath.EntryIdentity(parent)
	if err != nil {
		return nil, fmt.Errorf("identify parent of %s: %w", shallowest, err)
	}
	out := make([]hitl.ApprovedWriteRootCreation, 0, len(s.Create))
	for i, entry := range s.Create {
		c := hitl.ApprovedWriteRootCreation{
			Path: entry,
			File: s.CreationIsFile(entry),
		}
		if i == 0 {
			c.ParentIdentity = parentID
		}
		out = append(out, c)
	}
	return out, nil
}
