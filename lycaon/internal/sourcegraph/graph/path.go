package graph

import (
	"context"
	"errors"
	"io/fs"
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

// PrefixInventory pins every file matching an ASCII case-insensitive path
// prefix within the same invocation, up to the view's file cap.
type PrefixInventory interface {
	View
	FilesUnder(ctx context.Context, prefix string) ([]File, error)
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
	if len(s.paths) >= s.fileCap() {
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
	if narrow {
		var err error
		files, err = view.FilesAt(ctx, path)
		if err != nil && !errors.Is(err, ErrInventoryPartial) {
			return relation.Snapshot{}, err
		}
		partial = err != nil
		if len(files) > 1 || len(files) == 1 && files[0].Path != path {
			return relation.Snapshot{}, ErrRevoked
		}
	} else {
		partial = s.partial
		if i, ok := slices.BinarySearchFunc(s.inventory, path, func(f File, path string) int { return strings.Compare(f.Path, path) }); ok {
			files = s.inventory[i : i+1]
		}
	}
	subset := NewSourceWithBudget(s.cache, overlay{View: s.view, files: files, partial: partial}, s.parser, s.transient)
	subset.MaxFiles = s.MaxFiles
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
