package graph

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcegraph/filefacts"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// PathInventory pins exact paths within the same invocation. A later
// expansion cannot replace an earlier input or resurrect negative evidence.
type PathInventory interface {
	View
	FilesAt(ctx context.Context, reads Reads, paths ...string) ([]File, error)
	// Lists reports whether Files would return a file at the path. FilesAt can
	// return more, because it answers for whatever a query spells out.
	Lists(path string) bool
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
	FilesUnder(ctx context.Context, reads Reads, prefix string) ([]File, error)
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
	if s.subsetKey == key {
		return s.subset.Load(ctx, tables)
	}
	s.dropSubset()
	s.dropLive()
	view, narrow := s.view.(PathInventory)
	if !narrow {
		if err := s.list(ctx); err != nil {
			return relation.Snapshot{}, err
		}
	}
	var files []File
	partial := s.partial
	if i, ok := slices.BinarySearchFunc(s.inventory, path, func(f File, path string) int { return strings.Compare(f.Path, path) }); ok {
		files = []File{s.inventory[i]}
		partial = false
	} else if narrow {
		// A named file can be outside the ordinary listing or beyond its cap.
		var err error
		files, err = view.FilesAt(ctx, ReadsPath, path)
		if err != nil && !errors.Is(err, ErrInventoryPartial) {
			return relation.Snapshot{}, err
		}
		partial = err != nil
		if len(files) > 1 || len(files) == 1 && files[0].Path != path {
			return relation.Snapshot{}, ErrRevoked
		}
	}
	naming, known, err := s.namingFiles(ctx, files, false)
	if err != nil {
		return relation.Snapshot{}, err
	}
	if !known && slices.Contains(tables, "definitions") {
		files = nil
	}
	return s.loadSubset(ctx, key, "", tables, files, partial || !known, naming, nil)
}

// overlay pins a subset of files over an existing View.
type overlay struct {
	View
	files   []File
	prefix  string
	partial bool
}

func (o overlay) Files(_ context.Context, _ Reads) ([]File, error) {
	if o.partial {
		return o.files, ErrInventoryPartial
	}
	return o.files, nil
}

// loadSubset answers from a source over files alone and keeps it under key.
// The naming files decide what its modules and imports are called.
func (s *Source) loadSubset(ctx context.Context, key, prefix string, tables []string, files []File, partial bool, naming []File, bind *Stored) (relation.Snapshot, error) {
	subset := NewSourceWithBudget(s.cache, overlay{View: s.view, files: files, prefix: prefix, partial: partial}, s.parser, s.transient)
	defer func() {
		if s.subset != subset {
			_ = subset.Close()
		}
	}()
	subset.MaxFiles = s.MaxFiles
	subset.bind = bind
	if err := subset.charge(ctx, int64(1024+len(key))); err != nil {
		return relation.Snapshot{}, err
	}
	if bind == nil && naming != nil {
		layout, err := s.layoutFrom(ctx, naming, closure(tables).bindings(), &subset.releases)
		if err != nil {
			return relation.Snapshot{}, err
		}
		subset.named = &layout
	}
	if _, narrow := s.view.(PathInventory); narrow && prefix == "" {
		// The exact path has its own layout now, including cached package
		// markers. Its parse budget must not depend on an earlier listing.
		s.dropInventory()
	}
	result, err := subset.Load(ctx, tables)
	if err != nil {
		return relation.Snapshot{}, err
	}
	if result.ID != s.id.SnapshotID {
		return relation.Snapshot{}, ErrRevoked
	}
	s.subset, s.subsetKey = subset, key
	return result, nil
}

// LoadPrefix analyzes only the files a path prefix can match. What they refer to
// elsewhere comes from the stored facts of the project. Without those the whole
// listing is analyzed, and with it what only the prefix brings in. Relations
// that need every file or history are answered unscoped.
func (s *Source) LoadPrefix(ctx context.Context, tables []string, prefix string) (relation.Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	view, narrow := s.view.(PrefixInventory)
	if !narrow || prefix == "" || len(tables) == 0 || slices.ContainsFunc(tables, func(r string) bool { return !relation.PrefixLocal(r) }) {
		return s.load(ctx, tables)
	}
	if len(prefix) > 4096 || strings.ContainsAny(prefix, "\\\x00") {
		return relation.Snapshot{}, ErrRevoked
	}
	ctx, err := s.acquisition(ctx)
	if err != nil {
		return relation.Snapshot{}, err
	}
	key := fmt.Sprintf("prefix\x00%s\x00%q\x00%d", prefix, tables, relation.Room(ctx))
	if s.subsetKey == key {
		return s.subset.Load(ctx, tables)
	}
	s.dropLive()
	s.dropSubset()
	if !closure(tables).bindings() {
		s.dropInventory()
		return s.loadUnder(ctx, view, key, tables, prefix, nil)
	}
	return s.loadBound(ctx, view, key, tables, prefix)
}

// loadUnder analyzes the files under a prefix alone.
func (s *Source) loadUnder(ctx context.Context, view PrefixInventory, key string, tables []string, prefix string, bind *Stored) (relation.Snapshot, error) {
	files, partial, err := s.filesUnder(ctx, view, prefix)
	if err != nil {
		return relation.Snapshot{}, err
	}
	if bind != nil {
		return s.loadSubset(ctx, key, prefix, tables, sources(files), partial, nil, bind)
	}
	naming, known, err := s.namingFiles(ctx, files, closure(tables).bindings())
	if err != nil {
		return relation.Snapshot{}, err
	}
	return s.loadSubset(ctx, key, prefix, tables, sources(files), partial || !known, naming, nil)
}

func (s *Source) filesUnder(ctx context.Context, view PrefixInventory, prefix string) ([]File, bool, error) {
	files, err := view.FilesUnder(ctx, ReadsPath, prefix)
	if err != nil && !errors.Is(err, ErrInventoryPartial) {
		return nil, false, err
	}
	if len(files) > s.fileCap() {
		return nil, false, ErrLimit
	}
	for _, f := range files {
		if !relation.MatchesPrefix(f.Path, prefix) {
			return nil, false, ErrRevoked
		}
	}
	return files, err != nil, nil
}

// loadBound analyzes the files under a prefix and what they refer to.
func (s *Source) loadBound(ctx context.Context, view PrefixInventory, key string, tables []string, prefix string) (relation.Snapshot, error) {
	if facts, ok := s.view.(FactView); ok {
		s.dropInventory()
		var out relation.Snapshot
		ok, err := facts.ReadFacts(ctx, FactQuestion{Question: relation.Question{Prefix: prefix}}, func(files []File, partial bool, reader *filefacts.Reader) error {
			s.dropSubset()
			defer rollbackSlice(&s.liveReleases, 0)
			if err := s.chargeListing(ctx, &s.liveReleases, files); err != nil {
				return err
			}
			stored, err := s.NewStored(ctx, reader, files, partial)
			if err != nil {
				return err
			}
			stored.asks, stored.bound = true, map[boundKey]boundReference{}
			if out, err = s.loadUnder(ctx, view, key, tables, prefix, stored); err != nil {
				return err
			}
			if stored.err == nil && reader.Unread.Wanted() {
				return filefacts.ErrUnread
			}
			return stored.err
		})
		if err != nil {
			s.dropSubset()
			return relation.Snapshot{}, err
		}
		if ok {
			s.subset.bind = nil
			return out, nil
		}
		s.dropSubset()
	}
	if err := s.list(ctx); err != nil {
		return relation.Snapshot{}, err
	}
	files, partial, err := s.filesUnder(ctx, view, prefix)
	if err != nil {
		return relation.Snapshot{}, err
	}
	listed := map[string]bool{}
	for _, f := range s.listed {
		listed[f.Path] = true
	}
	extra := slices.DeleteFunc(slices.Clone(files), func(f File) bool { return listed[f.Path] })
	all := append(slices.Clone(s.listed), extra...)
	// With no stored bindings, parse the module namespaces these files can
	// refer to. Other languages can still supply manifests in the layout.
	languages := map[string]bool{}
	for _, f := range files {
		languages[moduleKey(f.Lang, "").lang] = true
	}
	needed := slices.DeleteFunc(sources(all), func(f File) bool {
		return !languages[moduleKey(f.Lang, "").lang]
	})
	return s.loadSubset(ctx, key, prefix, tables, needed, s.partial || partial, all, nil)
}

// namingFiles lists files together with the markers and manifests outside them
// that decide their names and, with bindings, those of their imports, so a
// scoped analysis reads them as a whole-inventory one does. It reports false
// when some of those could not be looked up.
func (s *Source) namingFiles(ctx context.Context, files []File, bindings bool) ([]File, bool, error) {
	if s.loaded && !s.partial {
		naming := slices.Clone(files)
		for _, file := range files {
			for _, marker := range markersAbove(file, bindings) {
				if i, ok := slices.BinarySearchFunc(s.listed, marker, func(f File, name string) int { return strings.Compare(f.Path, name) }); ok {
					naming = append(naming, s.listed[i])
				}
			}
		}
		return naming, true, nil
	}
	view, ok := s.view.(PathInventory)
	if !ok {
		return s.listed, !s.partial, nil
	}
	listed := make(map[string]bool, len(files))
	for _, f := range files {
		listed[f.Path] = true
	}
	var above []string
	for _, f := range files {
		for _, marker := range markersAbove(f, bindings) {
			if !listed[marker] && view.Lists(marker) {
				listed[marker] = true
				above = append(above, marker)
			}
		}
	}
	if len(above) == 0 {
		return files, true, nil
	}
	found, err := view.FilesAt(ctx, ReadsPath, above...)
	if err != nil && !errors.Is(err, ErrInventoryPartial) {
		return nil, false, err
	}
	return slices.Concat(files, found), err == nil, nil
}
