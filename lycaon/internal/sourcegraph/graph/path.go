package graph

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	stdpath "path"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// PathInventory pins an exact path within the same invocation. A later
// expansion cannot replace an earlier input or resurrect negative evidence.
type PathInventory interface {
	View
	FilesAt(ctx context.Context, path string) ([]File, error)
}

var _ relation.PathSource = (*Source)(nil)

func (s *Source) LoadPath(ctx context.Context, tables []string, path string) (relation.Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.acquisition(ctx)
	if err != nil {
		return relation.Snapshot{}, err
	}
	if !fs.ValidPath(path) || path == "." || len(path) > 4096 || strings.ContainsAny(path, "\\\x00") {
		return relation.Snapshot{}, ErrRevoked
	}
	for _, name := range tables {
		if !relation.PathLocal(name) {
			return relation.Snapshot{}, errors.New("relation requires complete inventory")
		}
	}
	if subset := s.paths[path]; subset != nil {
		return subset.Load(ctx, tables)
	}
	if len(s.paths) >= MaxFiles {
		return relation.Snapshot{}, ErrLimit
	}
	view, narrow := s.view.(PathInventory)
	if !narrow && !s.loaded {
		if err := s.list(ctx); err != nil {
			return relation.Snapshot{}, err
		}
	}
	mark := len(s.releases)
	defer func() {
		if s.paths[path] == nil {
			s.rollback(mark)
		}
	}()
	if err := s.charge(ctx, int64(1024+len(path))); err != nil {
		return relation.Snapshot{}, err
	}
	var files []File
	var partial bool
	var pk pythonPackages
	if narrow && !s.loaded {
		var err error
		files, err = view.FilesAt(ctx, path)
		if err != nil && !errors.Is(err, ErrInventoryPartial) {
			return relation.Snapshot{}, err
		}
		partial = err != nil
		if len(files) > 1 || len(files) == 1 && files[0].Path != path {
			return relation.Snapshot{}, ErrRevoked
		}
		if len(files) == 1 {
			pk, err = s.resolvePythonPackages(ctx, files)
			if err != nil {
				return relation.Snapshot{}, err
			}
			partial = partial || pk.uncertain(files[0])
		} else {
			pk = pythonPackages{}
		}
	} else {
		partial = s.partial
		pk = s.packages
		if i, ok := slices.BinarySearchFunc(s.inventory, path, func(f File, path string) int { return strings.Compare(f.Path, path) }); ok {
			files = s.inventory[i : i+1]
		}
	}
	subset := NewSourceWithBudget(s.cache, overlay{View: s.view, files: files, partial: partial}, s.parser, s.transient)
	subset.packages = pk
	s.releases = append(s.releases, func() { _ = subset.Close() })
	result, err := subset.Load(ctx, tables)
	if err != nil {
		return relation.Snapshot{}, err
	}
	if result.ID != s.id.SnapshotID {
		return relation.Snapshot{}, ErrRevoked
	}
	if s.paths == nil {
		s.paths = make(map[string]*Source)
	}
	s.paths[path] = subset
	return result, nil
}

// resolvePythonPackages resolves the __init__.py marker state for every
// enclosing directory of the Python files in files. When the view implements
// PythonPackageView, the view answers directly for both wide and narrow scans.
func (s *Source) resolvePythonPackages(ctx context.Context, files []File) (pythonPackages, error) {
	dirs := map[string]struct{}{}
	for _, f := range files {
		if f.Lang != "python" {
			continue
		}
		for dir := stdpath.Dir(f.Path); dir != "." && dir != "/"; dir = stdpath.Dir(dir) {
			dirs[dir] = struct{}{}
		}
	}
	pk := pythonPackages{}
	if len(dirs) == 0 {
		return pk, nil
	}
	if pv, ok := s.view.(PythonPackageView); ok {
		for _, dir := range slices.Sorted(maps.Keys(dirs)) {
			if prev, seen := s.packages[dir]; seen && prev != PackageMarkerUnknown {
				pk[dir] = prev
				continue
			}
			state, err := pv.PythonPackageMarker(ctx, dir)
			if err != nil {
				return nil, err
			}
			pk[dir] = state
		}
		return pk, nil
	}
	present := map[string]bool{}
	for _, f := range files {
		if f.Lang == "python" && stdpath.Base(f.Path) == "__init__.py" {
			present[stdpath.Dir(f.Path)] = true
		}
	}
	for dir := range dirs {
		switch {
		case present[dir]:
			pk[dir] = PackageMarkerPresent
		case s.partial:
			pk[dir] = PackageMarkerUnknown
		default:
			pk[dir] = PackageMarkerAbsent
		}
	}
	return pk, nil
}
