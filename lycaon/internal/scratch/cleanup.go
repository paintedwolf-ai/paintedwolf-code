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

func (f *Folders) removeAreas(name string, areas listedAreas) error {
	var finish func(bool) error
	if f.releaseDatabase != nil {
		var err error
		finish, err = f.releaseDatabase(name)
		if err != nil {
			return err
		}
	}
	err := areas.remove()
	if finish == nil {
		return err
	}
	// A database created between listing and the claim was never selected.
	// Its name history must survive with it.
	if err == nil {
		path, lookupErr := f.DatabasePath(name)
		if lookupErr == nil {
			_, lookupErr = os.Lstat(path)
		}
		switch {
		case lookupErr == nil:
			err = fmt.Errorf("session database still present: %s", path)
		case !errors.Is(lookupErr, fs.ErrNotExist):
			err = lookupErr
		}
	}
	return errors.Join(err, finish(err == nil))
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
func (f *Folders) Remove(names ...string) error {
	ctx := context.Background()
	listed, err := f.listAreas(ctx, workAreaParents)
	if err != nil {
		return err
	}
	groups, err := f.matchAreas(ctx, listed, names)
	if err != nil {
		return err
	}
	var errs []error
	for _, name := range names {
		errs = append(errs, f.removeAreas(name, groups[name]))
	}
	return errors.Join(errs...)
}

// Hold claims a session so its work areas can be removed. It reports false while
// the session is in use. Calling release ends the claim.
type Hold func(sessionID string) (release func(), ok bool)

func (f *Folders) Reclaim(ctx context.Context, hold Hold) ([]string, error) {
	listed, err := f.listAreas(ctx, workAreaParents)
	if err != nil {
		return nil, err
	}
	if f.names == nil {
		return nil, ErrNameUnavailable
	}
	names, err := f.names.ListSessionWorkAreaNames(ctx)
	if err != nil {
		return nil, err
	}
	groups, err := f.matchAreas(ctx, listed, names)
	if err != nil {
		return nil, err
	}
	var kept []string
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(groups)) {
		if err := ctx.Err(); err != nil {
			return kept, errors.Join(append(errs, err)...)
		}
		areas := groups[name]
		// A renamed area and its chat's reservation stay together.
		if slices.ContainsFunc(areas, func(a listedArea) bool { return filepath.Base(a.location.Rel) != name }) {
			kept = append(kept, name)
			continue
		}
		release, ok := hold(name)
		if !ok {
			kept = append(kept, name)
			continue
		}
		errs = append(errs, f.removeAreas(name, areas))
		release()
	}
	return kept, errors.Join(errs...)
}

// ClearOffline clears scratch and saved databases while no engine is running.
func (f *Folders) ClearOffline(ctx context.Context) error {
	listed, err := f.listAreas(ctx, []string{enginepaths.ScratchDirName, enginepaths.SessionDatabaseDirName})
	if err != nil {
		return err
	}
	return listed.remove()
}
