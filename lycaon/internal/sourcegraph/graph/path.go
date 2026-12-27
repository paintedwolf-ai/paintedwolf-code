package graph

import (
	"context"
	"errors"
	"io/fs"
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
	var packageUncertain bool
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
			pk, packageUncertain, err = enclosingPythonPackages(ctx, view, files[0])
			if err != nil {
				return relation.Snapshot{}, err
			}
			partial = partial || packageUncertain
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
	subset.packageUncertain = packageUncertain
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

// enclosingPythonPackages checks at most the ancestor directories of f for
// __init__.py markers when the full inventory has not been loaded. If any
// parent marker cannot be read (ErrInventoryPartial), uncertain is true so
// callers report an incomplete result instead of guessing another module name.
func enclosingPythonPackages(ctx context.Context, view PathInventory, f File) (pythonPackages, bool, error) {
	pk := packagesOf([]File{f})
	if f.Lang != "python" {
		return pk, false, nil
	}
	dir := stdpath.Dir(f.Path)
	if stdpath.Base(f.Path) == "__init__.py" {
		dir = stdpath.Dir(dir)
	}
	var uncertain bool
	for ; dir != "." && dir != "/"; dir = stdpath.Dir(dir) {
		marker := dir + "/__init__.py"
		found, err := view.FilesAt(ctx, marker)
		if err != nil {
			if errors.Is(err, ErrInventoryPartial) {
				uncertain = true
				continue
			}
			return nil, false, err
		}
		if len(found) > 1 || (len(found) == 1 && found[0].Path != marker) {
			return nil, false, ErrRevoked
		}
		if len(found) == 1 && found[0].Lang == "python" {
			pk[dir] = true
		}
	}
	return pk, uncertain, nil
}
