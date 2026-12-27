package scratch

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
)

// DatabaseClaims retires live chat database views while Folders clears their
// directories and reports chats whose release is still unfinished.
type DatabaseClaims interface {
	Clear(ctx context.Context, name string) (finish func() error, err error)
	Pending() []string
}

// BindDatabases restores namespace reservations before serving registry mutations.
// Only directories assigned to an existing session may restore state.
func (f *Folders) BindDatabases(ctx context.Context, restore func(session, name, dir string) error, claims DatabaseClaims) error {
	f.databases = claims
	path := filepath.Join(f.stateRoot, enginepaths.SessionDatabaseDirName)
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return ErrNameUnavailable
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		id, found, err := f.SessionFor(ctx, entry.Name())
		// Both speak of this one chat, whose own requests report them.
		if errors.Is(err, ErrMigrationPending) || errors.Is(err, ErrInvalidSessionID) {
			continue
		}
		if err != nil {
			return err
		}
		if found {
			if err := restore(id, entry.Name(), filepath.Join(path, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

func (f *Folders) DatabasePath(name string) (string, error) {
	id, err := f.sessionID(name)
	if err != nil {
		return "", err
	}
	root := filepath.Join(fspath.CanonicalPath(f.stateRoot), enginepaths.SessionDatabaseDirName)
	if info, err := os.Lstat(root); err == nil && !info.IsDir() || err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", ErrNameUnavailable
	}
	return filepath.Join(root, id), nil
}

func (f *Folders) CreateDatabase(name string) error {
	id, err := f.sessionID(name)
	if err != nil {
		return err
	}
	_, err = fseffect.MkdirAll(fseffect.Location{Root: f.stateRoot, Rel: filepath.Join(enginepaths.SessionDatabaseDirName, id)}, 0700)
	return err
}
