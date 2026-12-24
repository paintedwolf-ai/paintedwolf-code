package scratch

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
)

// ErrMigrationPending marks a legacy work area that must be moved before use.
var ErrMigrationPending = errors.New("session work area migration is pending")

// ErrNameUnavailable marks a session without a usable durable work-area name.
var ErrNameUnavailable = errors.New("session work area name is unavailable")

var workAreaParents = []string{enginepaths.ScratchDirName, enginepaths.SessionOutputDirName}

// SessionName returns the current work-area name if both legacy paths have moved.
func (f *Folders) SessionName(ctx context.Context, id string) (string, error) {
	if f.names == nil {
		return "", ErrNameUnavailable
	}
	name, found, err := f.names.NameFor(ctx, id)
	if err != nil {
		return "", err
	}
	if !found || name == "" {
		return "", ErrNameUnavailable
	}
	if err := f.requireMoved(id, name); err != nil {
		return "", err
	}
	return name, nil
}

// existingFolder returns the folder name of a session that has one. A session
// without a name has none; a pending migration or a folder of another session is
// an error.
func (f *Folders) existingFolder(ctx context.Context, sessionID string) (string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	if f == nil || f.names == nil {
		return "", false, ErrNameUnavailable
	}
	name, found, err := f.names.NameFor(ctx, sessionID)
	if err != nil {
		return "", false, err
	}
	if !found || name == "" {
		return "", false, nil
	}
	if err := f.requireMoved(sessionID, name); err != nil {
		return "", false, err
	}
	folder, err := f.sessionID(name)
	if err != nil {
		return "", false, err
	}
	owner, found, err := f.SessionFor(ctx, folder)
	if err != nil {
		return "", false, err
	}
	if !found || owner != sessionID {
		return "", false, fmt.Errorf("session folder %q is not owned by session %q", folder, sessionID)
	}
	return folder, true, nil
}

func existingDir(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, fmt.Errorf("session path %q is not a directory", path)
	}
	return true, nil
}

// ExistingOutputDir returns a session's output directory without creating it.
func (f *Folders) ExistingOutputDir(ctx context.Context, sessionID string) (string, bool, error) {
	folder, found, err := f.existingFolder(ctx, sessionID)
	if err != nil || !found {
		return "", false, err
	}
	dir := enginepaths.SessionOutputUnder(fspath.CanonicalPath(f.stateRoot), folder)
	if exists, err := existingDir(dir); err != nil || !exists {
		return "", false, err
	}
	return dir, true, nil
}

// ExistingScratchExportDirs returns a session's scratch directory and the host's
// export records for it, without creating either.
func (f *Folders) ExistingScratchExportDirs(ctx context.Context, sessionID string) (scratchDir, exportMetaDir string, exists bool, err error) {
	folder, found, err := f.existingFolder(ctx, sessionID)
	if err != nil || !found {
		return "", "", false, err
	}
	root := fspath.CanonicalPath(f.stateRoot)
	scratchDir = enginepaths.SessionScratchUnder(root, folder)
	exportMetaDir = enginepaths.ScratchExportMetaUnder(root, folder)
	for _, dir := range []string{exportMetaDir, scratchDir} {
		if exists, err := existingDir(dir); err != nil || !exists {
			return "", "", false, err
		}
	}
	return scratchDir, exportMetaDir, true, nil
}

// SessionFor returns the usable session associated with a folder name.
func (f *Folders) SessionFor(ctx context.Context, name string) (string, bool, error) {
	if f.names == nil {
		return "", false, ErrNameUnavailable
	}
	id, found, err := f.names.SessionFor(ctx, name)
	if err != nil || !found {
		return "", false, err
	}
	if err := f.requireMoved(id, name); err != nil {
		return "", false, err
	}
	return id, true, nil
}

// OwnerForPath resolves a usable work area for Files.
func (f *Folders) OwnerForPath(ctx context.Context, path string) (string, string, bool) {
	if f == nil {
		return "", "", false
	}
	folder, name, ok := enginepaths.SessionScratchOwner(fspath.CanonicalPath(f.stateRoot), fspath.CanonicalPath(path))
	if !ok {
		return "", "", false
	}
	owner, found, err := f.SessionFor(ctx, name)
	return folder, owner, err == nil && found
}

// OutputOwnerForPath resolves a usable session-output area for Files.
func (f *Folders) OutputOwnerForPath(ctx context.Context, path string) (string, string, bool) {
	if f == nil {
		return "", "", false
	}
	stateRoot := fspath.CanonicalPath(f.stateRoot)
	rel, err := filepath.Rel(enginepaths.SessionOutputRootUnder(stateRoot), fspath.CanonicalPath(path))
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", "", false
	}
	name, _, _ := strings.Cut(rel, string(filepath.Separator))
	owner, found, err := f.SessionFor(ctx, name)
	if err != nil || !found {
		return "", "", false
	}
	return enginepaths.SessionOutputUnder(stateRoot, name), owner, true
}

// IsLegacySessionName keeps legacy folders until the session is migrated.
func (f *Folders) IsLegacySessionName(ctx context.Context, name string) (bool, error) {
	if f.names == nil {
		return false, ErrNameUnavailable
	}
	_, found, err := f.names.NameFor(ctx, name)
	return found, err
}

func (f *Folders) requireMoved(id, name string) error {
	if err := f.pending[id]; err != nil {
		return err
	}
	if id == name {
		return nil
	}
	if _, err := f.sessionID(id); err != nil {
		return err
	}
	for _, parent := range workAreaParents {
		oldPath := filepath.Join(f.stateRoot, parent, id)
		if _, err := os.Lstat(oldPath); err == nil {
			return fmt.Errorf("%w: %s for %q", ErrMigrationPending, parent, id)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%w: %s for %q: %w", ErrMigrationPending, parent, id, err)
		}
	}
	return nil
}

// MigrateLegacy moves assigned UUID work areas before launch or reclaim.
// Each same-parent rename is guarded by the original entry identity.
func (f *Folders) MigrateLegacy(ctx context.Context) error {
	if f.names == nil {
		return ErrNameUnavailable
	}
	folders := make(map[string]bool)
	for _, parent := range workAreaParents {
		entries, err := os.ReadDir(filepath.Join(f.stateRoot, parent))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			folders[entry.Name()] = true
		}
	}
	ids := make([]string, 0, len(folders))
	for id := range folders {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	pending := make(map[string]error)
	var failures []error
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		name, found, err := f.names.NameFor(ctx, id)
		if err != nil {
			return err
		}
		if !found || name == "" || name == id {
			continue
		}
		if err := f.renameLegacy(id, name); err != nil {
			err = fmt.Errorf("%w: session %q: %w", ErrMigrationPending, id, err)
			pending[id] = err
			failures = append(failures, err)
		}
	}
	f.pending = pending
	return errors.Join(failures...)
}

type legacyMove struct{ from, to, identity string }

func (f *Folders) renameLegacy(id, name string) error {
	if _, err := f.sessionID(name); err != nil {
		return err
	}
	var moves []legacyMove
	for _, parent := range workAreaParents {
		from, to := filepath.Join(parent, id), filepath.Join(parent, name)
		original := filepath.Join(f.stateRoot, from)
		info, err := os.Lstat(original)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("%q is not a directory", from)
		}
		if _, err := os.Lstat(filepath.Join(f.stateRoot, to)); err == nil {
			return fmt.Errorf("destination %q: %w", to, fs.ErrExist)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		identity, err := fspath.EntryIdentity(original)
		if err != nil {
			return err
		}
		moves = append(moves, legacyMove{from, to, identity})
	}
	for _, move := range moves {
		if err := fseffect.RenameGuarded(f.stateRoot, move.from, move.to, move.identity); err != nil {
			return err
		}
	}
	return nil
}
