package scratch

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
)

type listedArea struct {
	location fseffect.Location
	identity string
}

type listedAreas []listedArea

func (f *Folders) listAreas(ctx context.Context, parents []string) (listedAreas, error) {
	var listed listedAreas
	for _, parent := range parents {
		root := filepath.Join(f.stateRoot, parent)
		info, err := os.Lstat(root)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("session work area is not a directory: %s", root)
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			name, err := f.sessionID(entry.Name())
			if err != nil {
				return nil, err
			}
			loc := fseffect.Location{Root: f.stateRoot, Rel: filepath.Join(parent, name)}
			id, err := fspath.EntryIdentity(filepath.Join(root, name))
			if err != nil {
				return nil, err
			}
			listed = append(listed, listedArea{loc, id})
		}
	}
	return listed, nil
}

func (f *Folders) matchAreas(ctx context.Context, listed listedAreas, names []string) (map[string]listedAreas, error) {
	assigned := make(map[string]bool, len(names))
	for _, name := range names {
		if _, err := f.sessionID(name); err != nil {
			return nil, err
		}
		assigned[name] = true
	}
	return listed.group(ctx, assigned)
}

// Only a parent with unassigned entries needs a second lookup. Ask the
// filesystem which of those entries a chat can reach by its saved name.
func (listed listedAreas) group(ctx context.Context, assigned map[string]bool) (map[string]listedAreas, error) {
	unknown := map[string]map[string]string{}
	for _, area := range listed {
		if !assigned[filepath.Base(area.location.Rel)] {
			parent := area.parent()
			if unknown[parent] == nil {
				unknown[parent] = map[string]string{}
			}
			unknown[parent][area.identity] = ""
		}
	}
	for parent, matches := range unknown {
		for name := range assigned {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			id, err := fspath.EntryIdentity(filepath.Join(parent, name))
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if prior, ok := matches[id]; ok {
				if prior != "" {
					return nil, fmt.Errorf("session work area matches both %q and %q", prior, name)
				}
				matches[id] = name
			}
		}
	}
	groups := map[string]listedAreas{}
	for _, area := range listed {
		name := unknown[area.parent()][area.identity]
		if name == "" {
			name = filepath.Base(area.location.Rel)
		}
		for _, prior := range groups[name] {
			if prior.parent() == area.parent() {
				return nil, fmt.Errorf("multiple entries match session folder %q", name)
			}
		}
		groups[name] = append(groups[name], area)
	}
	return groups, nil
}

func (a listedArea) parent() string {
	return filepath.Join(a.location.Root, filepath.Dir(a.location.Rel))
}

func (f *Folders) removeAreas(ctx context.Context, name string, areas listedAreas) error {
	var dbArea *listedArea
	var otherAreas listedAreas
	for i := range areas {
		if filepath.Dir(areas[i].location.Rel) == enginepaths.SessionDatabaseDirName {
			dbArea = &areas[i]
		} else {
			otherAreas = append(otherAreas, areas[i])
		}
	}
	clearDB, err := f.databaseClearSelected(name, dbArea)
	if err != nil {
		return err
	}
	if !clearDB {
		return otherAreas.remove()
	}
	var finish func() error
	if f.databases != nil {
		finish, err = f.databases.Clear(ctx, name)
		if err != nil {
			return err
		}
	}
	var dbErr error
	if dbArea != nil {
		dbErr = listedAreas{*dbArea}.remove()
	}
	otherErr := otherAreas.remove()
	var finishErr error
	if dbErr == nil && finish != nil {
		finishErr = finish()
	}
	return errors.Join(dbErr, otherErr, finishErr)
}

// databaseClearSelected compares the chat database currently on disk under the
// claim with what was listed. A database created or replaced after listing was
// never selected and keeps its view and name history.
func (f *Folders) databaseClearSelected(name string, dbArea *listedArea) (bool, error) {
	path, err := f.DatabasePath(name)
	if err != nil {
		return false, err
	}
	currentID, err := fspath.EntryIdentity(path)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return dbArea != nil && dbArea.identity == currentID, nil
}

func (areas listedAreas) remove() error {
	var errs []error
	for _, area := range areas {
		loc := area.location
		if err := fseffect.RemoveTreeGuarded(loc, area.identity); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, fmt.Errorf("remove session folder %q: %w", loc.Rel, err))
		}
	}
	return errors.Join(errs...)
}

// Remove releases the listed work areas of deleted chats.
func (f *Folders) Remove(ctx context.Context, names ...string) error {
	listed, err := f.listAreas(ctx, workAreaParents)
	if err != nil {
		return err
	}
	groups, err := f.matchAreas(ctx, listed, names)
	if err != nil {
		return err
	}
	return f.removeGroups(ctx, groups, names)
}

// ClearOffline clears scratch and saved databases while no engine is running.
func (f *Folders) ClearOffline(ctx context.Context) error {
	listed, err := f.listAreas(ctx, []string{enginepaths.ScratchDirName, enginepaths.SessionDatabaseDirName})
	if err != nil {
		return err
	}
	groups, err := listed.group(ctx, nil)
	if err != nil {
		return err
	}
	return f.removeGroups(ctx, groups, slices.Sorted(maps.Keys(groups)))
}

// HoldDatabase serializes opening a chat's database with clearing it.
func (f *Folders) HoldDatabase(ctx context.Context, name string) (func(), error) {
	if _, err := f.sessionID(name); err != nil {
		return nil, err
	}
	return f.databaseAccess.Acquire(ctx, name)
}

func (f *Folders) removeGroups(ctx context.Context, groups map[string]listedAreas, names []string) error {
	var errs []error
	for _, name := range names {
		unlock, err := f.HoldDatabase(ctx, name)
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		errs = append(errs, f.removeAreas(ctx, name, groups[name]))
		unlock()
	}
	return errors.Join(errs...)
}
