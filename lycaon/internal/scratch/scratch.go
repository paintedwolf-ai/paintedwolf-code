// Package scratch owns session work areas: writable intermediates and host-owned
// command output copies. Both live until chat deletion or idle-session cleanup.
package scratch

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/projectroot"
)

// ErrInvalidSessionID marks a session id that cannot name one folder.
var ErrInvalidSessionID = errors.New("invalid session id")

// Folders locates, creates, measures, and removes both session work areas
// under one engine state root.
type Folders struct {
	stateRoot       string
	releaseDatabase func(string) (func(bool) error, error)
	names           Names
	pending         map[string]error
}

// New locates session work areas under stateRoot.
func New(stateRoot string) *Folders {
	return &Folders{stateRoot: filepath.Clean(strings.TrimSpace(stateRoot))}
}

// BindNames installs the session store before session work areas are opened.
func (f *Folders) BindNames(names Names) { f.names = names }

// Directories carries distinct scratch, host-owned export metadata, and output
// capabilities. Preparing Output or ExportMeta adds no command write authority.
type Directories struct{ Scratch, Output, ExportMeta, Database string }

// Ensure prepares folders beneath the host state root without following links.
// No session capability is returned when preparation fails.
func (f *Folders) Ensure(sessionID string) (Directories, error) {
	id, err := f.sessionID(sessionID)
	if err != nil {
		return Directories{}, err
	}
	canonRoot := fspath.CanonicalPath(f.stateRoot)
	dirs := Directories{
		Scratch:    enginepaths.SessionScratchUnder(canonRoot, id),
		Output:     enginepaths.SessionOutputUnder(canonRoot, id),
		ExportMeta: enginepaths.ScratchExportMetaUnder(canonRoot, id),
		Database:   filepath.Join(canonRoot, enginepaths.SessionDatabaseDirName, id),
	}
	for _, rel := range []string{
		filepath.Join(enginepaths.ScratchDirName, id, enginepaths.ProgramTempDirName),
		filepath.Join(enginepaths.SessionOutputDirName, id),
		filepath.Join(enginepaths.ScratchExportMetaDirName, id),
	} {
		if _, err := fseffect.MkdirAll(fseffect.Location{Root: f.stateRoot, Rel: rel}, 0700); err != nil {
			return Directories{}, fmt.Errorf("prepare session folder %q: %w", id, err)
		}
	}
	return dirs, nil
}

// RemoveScratch deletes only the writable scratch folder and its host-owned
// export metadata of the given sessions, leaving host-owned output views
// untouched. A missing folder is not an error.
func (f *Folders) RemoveScratch(sessionIDs ...string) error {
	return f.removeParents([]string{enginepaths.ScratchDirName, enginepaths.ScratchExportMetaDirName}, sessionIDs...)
}

// DirectoriesFor returns the canonical scratch and output paths for sessionID
// without creating directories on disk.
func (f *Folders) DirectoriesFor(ctx context.Context, sessionID string) (Directories, error) {
	if f == nil || f.stateRoot == "" || f.stateRoot == "." {
		return Directories{}, errors.New("session folders have no engine state root")
	}
	name, err := f.SessionName(ctx, sessionID)
	if err != nil {
		return Directories{}, err
	}
	id, err := f.sessionID(name)
	if err != nil {
		return Directories{}, err
	}
	root := fspath.CanonicalPath(f.stateRoot)
	return Directories{
		Scratch: enginepaths.SessionScratchUnder(root, id),
		Output:  enginepaths.SessionOutputUnder(root, id),
	}, nil
}

// SessionAreasFor returns the canonical scratch and output areas for sessionID
// without creating directories on disk.
func (f *Folders) SessionAreasFor(ctx context.Context, sessionID string) (projectroot.SessionAreas, error) {
	dirs, err := f.DirectoriesFor(ctx, sessionID)
	if err != nil {
		return projectroot.SessionAreas{}, err
	}
	return projectroot.SessionAreas{Scratch: dirs.Scratch, Output: dirs.Output}, nil
}

// Remove deletes scratch, export metadata, and output folders of the given sessions.
// A missing folder is not an error.
func (f *Folders) Remove(sessionIDs ...string) error {
	return f.removeParents(append(append([]string(nil), workAreaParents...), enginepaths.ScratchExportMetaDirName), sessionIDs...)
}

func (f *Folders) removeParents(parents []string, sessionIDs ...string) error {
	var errs []error
	for _, session := range sessionIDs {
		id, err := f.sessionID(session)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		var finish func(bool) error
		if f.releaseDatabase != nil && slices.Contains(parents, enginepaths.SessionDatabaseDirName) {
			finish, err = f.releaseDatabase(id)
			if err != nil {
				errs = append(errs, err)
				continue
			}
		}
		success := true
		for _, parent := range parents {
			location := fseffect.Location{Root: f.stateRoot, Rel: filepath.Join(parent, id)}
			identity, err := fspath.EntryIdentity(filepath.Join(location.Root, location.Rel))
			if err == nil {
				err = fseffect.RemoveTreeGuarded(location, identity)
			}
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				success = false
				errs = append(errs, fmt.Errorf("remove session folder %q: %w", id, err))
			}
		}
		if finish != nil {
			if err := finish(success); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// Hold claims a session so its work areas can be removed. It reports false while
// the session is in use; release ends the claim.
type Hold func(sessionID string) (release func(), ok bool)

// Reclaim clears session scratch, its export metadata and private databases.
// Published output views have a separate lifetime.
var reclaimParents = []string{enginepaths.ScratchDirName, enginepaths.SessionDatabaseDirName, enginepaths.ScratchExportMetaDirName}

func (f *Folders) Reclaim(ctx context.Context, hold Hold) ([]string, error) {
	names := map[string]bool{}
	for _, parent := range reclaimParents {
		root := filepath.Join(f.stateRoot, parent)
		entries, err := os.ReadDir(root)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("list session folders: %w", err)
		}
		for _, entry := range entries {
			names[entry.Name()] = true
		}
	}
	ordered := make([]string, 0, len(names))
	for name := range names {
		ordered = append(ordered, name)
	}
	sort.Strings(ordered)
	var kept []string
	var errs []error
	for _, name := range ordered {
		if err := ctx.Err(); err != nil {
			return kept, err
		}
		release, ok := hold(name)
		if !ok {
			kept = append(kept, name)
			continue
		}
		err := f.removeParents(reclaimParents, name)
		release()
		if err != nil {
			errs = append(errs, err)
		}
	}
	return kept, errors.Join(errs...)
}

// Inventory reports whether any reclaimable area holds a file and the bytes
// its files occupy. Empty folders are not content.
func (f *Folders) Inventory(ctx context.Context) (present bool, bytes int64, err error) {
	for _, parent := range reclaimParents {
		root := filepath.Join(f.stateRoot, parent)
		err = filepath.WalkDir(root, func(_ string, d fs.DirEntry, walkErr error) error {
			if errors.Is(walkErr, fs.ErrNotExist) {
				return nil
			}
			if walkErr != nil {
				return walkErr
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			info, err := d.Info()
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			present = true
			bytes += info.Size()
			return nil
		})
		if err != nil {
			return present, bytes, err
		}
	}

	return present, bytes, err
}

// sessionID validates one exact child name for both session areas.
func (f *Folders) sessionID(sessionID string) (string, error) {
	if f == nil || f.stateRoot == "" || f.stateRoot == "." {
		return "", errors.New("session folders have no engine state root")
	}
	id := strings.TrimSpace(sessionID)
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, `/\`) || strings.ContainsRune(id, 0) {
		return "", fmt.Errorf("%w: %q", ErrInvalidSessionID, sessionID)
	}
	return id, nil
}
