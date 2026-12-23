package graph

import (
	"context"
	"errors"
	"io/fs"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// PathInventory pins exact paths within the same invocation. A later
// expansion cannot replace an earlier input or resurrect negative evidence.
type PathInventory interface {
	View
	FilesAt(ctx context.Context, paths ...string) ([]File, error)
}

// SelectFiles returns the listed files at the given paths.
func SelectFiles(files []File, paths []string) []File {
	var out []File
	for _, f := range files {
		if slices.Contains(paths, f.Path) {
			out = append(out, f)
		}
	}
	return out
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
	key := "path\x00" + path
	if subset := s.paths[key]; subset != nil {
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
		if s.paths[key] == nil {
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
	outer, known, err := s.outerLayout(ctx, files)
	if err != nil {
		return relation.Snapshot{}, err
	}
	subset := NewSourceWithBudget(s.cache, overlay{View: s.view, files: files, partial: partial || !known}, s.parser, s.transient)
	subset.MaxFiles = s.MaxFiles
	subset.outer = outer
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
	s.paths[key] = subset
	return result, nil
}

// LoadPrefix analyzes only the files a path prefix can match. When the view
// implements PrefixInventory, it builds a subset source over FilesUnder and
// binds cross-prefix references through the whole-inventory export index (or
// marks uncertain outside sets with outside_scope when unavailable). Relations
// that need the whole inventory or history are answered unscoped.
func (s *Source) LoadPrefix(ctx context.Context, tables []string, prefix string) (relation.Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if prefix == "" || len(tables) == 0 {
		return s.load(ctx, tables, "")
	}
	for _, r := range tables {
		if !relation.PrefixLocal(r) {
			return s.load(ctx, tables, "")
		}
	}
	if len(prefix) > 4096 || strings.ContainsAny(prefix, "\\\x00") {
		return relation.Snapshot{}, ErrRevoked
	}
	view, narrow := s.view.(PrefixInventory)
	if !narrow {
		return s.load(ctx, tables, prefix)
	}
	ctx, err := s.acquisition(ctx)
	if err != nil {
		return relation.Snapshot{}, err
	}
	return s.loadPrefixSubset(ctx, view, tables, prefix)
}

func (s *Source) loadPrefixSubset(ctx context.Context, view PrefixInventory, tables []string, prefix string) (relation.Snapshot, error) {
	want := closure(tables)
	s.live = nil
	rollbackSlice(&s.liveReleases, 0)
	var ext *summaryView
	if want.bindings() {
		var err error
		ext, err = s.prefixExportIndex(ctx)
		if err != nil {
			return relation.Snapshot{}, err
		}
	} else {
		s.dropUnusedCompact()
	}
	key := "prefix\x00" + asciiLower(prefix)
	if subset := s.paths[key]; subset != nil {
		s.dropOtherSubsetsLive(subset)
		subset.prefixBind = &prefixBinding{prefix: prefix, index: ext}
		before := subset.CallRowsBuilt()
		result, err := subset.Load(ctx, tables)
		s.callRowsBuilt += subset.CallRowsBuilt() - before
		if err != nil {
			return relation.Snapshot{}, err
		}
		if result.ID != s.id.SnapshotID {
			return relation.Snapshot{}, ErrRevoked
		}
		return result, nil
	}
	s.dropOtherSubsetsLive(nil)
	if len(s.paths) >= s.fileCap() {
		return relation.Snapshot{}, ErrLimit
	}
	mark := len(s.releases)
	defer func() {
		if s.paths[key] == nil {
			s.rollback(mark)
		}
	}()
	if err := s.charge(ctx, int64(1024+len(prefix))); err != nil {
		return relation.Snapshot{}, err
	}
	files, err := view.FilesUnder(ctx, prefix)
	if err != nil && !errors.Is(err, ErrInventoryPartial) {
		return relation.Snapshot{}, err
	}
	partial := err != nil
	if len(files) > s.fileCap() {
		return relation.Snapshot{}, ErrLimit
	}
	for _, f := range files {
		if !relation.MatchesPrefix(f.Path, prefix) {
			return relation.Snapshot{}, ErrRevoked
		}
	}
	outer, known, err := s.outerLayout(ctx, files)
	if err != nil {
		return relation.Snapshot{}, err
	}
	subset := NewSourceWithBudget(s.cache, overlay{View: s.view, files: files, partial: partial || !known}, s.parser, s.transient)
	subset.MaxFiles = s.MaxFiles
	subset.outer = outer
	subset.prefixBind = &prefixBinding{prefix: prefix, index: ext}
	s.releases = append(s.releases, func() { _ = subset.Close() })
	result, err := subset.Load(ctx, tables)
	s.callRowsBuilt += subset.CallRowsBuilt()
	if err != nil {
		return relation.Snapshot{}, err
	}
	if result.ID != s.id.SnapshotID {
		return relation.Snapshot{}, ErrRevoked
	}
	if s.paths == nil {
		s.paths = make(map[string]*Source)
	}
	s.paths[key] = subset
	return result, nil
}

// outerLayout finds the layout markers outside files that decide how they are
// named, so a scoped analysis gives them the names a whole-inventory one does.
// It reports false when some of those markers could not be looked up.
func (s *Source) outerLayout(ctx context.Context, files []File) (sourceLayout, bool, error) {
	if s.loaded && !s.partial {
		return layoutOf(s.inventory), true, nil
	}
	view, ok := s.view.(PathInventory)
	if !ok {
		return layoutOf(s.inventory), !s.partial, nil
	}
	listed := make(map[string]bool, len(files))
	for _, f := range files {
		listed[f.Path] = true
	}
	var above []string
	for _, f := range files {
		for _, marker := range markersAbove(f) {
			if !listed[marker] {
				listed[marker] = true
				above = append(above, marker)
			}
		}
	}
	if len(above) == 0 {
		return nil, true, nil
	}
	found, err := view.FilesAt(ctx, above...)
	if err != nil && !errors.Is(err, ErrInventoryPartial) {
		return nil, false, err
	}
	return layoutOf(found), err == nil, nil
}
