package graph

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/textfile"
)

// TextView is an optional capability on View for streaming file text through
// the host's single file reader without materializing the folder in memory.
type TextView interface {
	View
	ListTextPaths(ctx context.Context) (paths []string, partial bool, err error)
	OpenText(ctx context.Context, path string, explicit bool) (file relation.TextFile, ok bool, omitted bool, err error)
}

var _ relation.TextSource = (*Source)(nil)

// SnapshotID returns the pinned snapshot ID for this source.
func (s *Source) SnapshotID() string {
	return s.id.SnapshotID
}

// ListTextPaths lists readable text file paths in deterministic sorted order.
func (s *Source) ListTextPaths(ctx context.Context) ([]string, bool, error) {
	if err := s.view.Validate(ctx); err != nil {
		return nil, false, err
	}
	if tv, ok := s.view.(TextView); ok {
		return tv.ListTextPaths(ctx)
	}
	files, err := s.view.Files(ctx, nil)
	partial := errors.Is(err, ErrInventoryPartial)
	if err != nil && !partial {
		return nil, false, err
	}
	paths := make([]string, 0, len(files))
	for _, f := range files {
		paths = append(paths, f.Path)
	}
	slices.Sort(paths)
	return slices.Compact(paths), partial, nil
}

// OpenText opens one readable text file through the view's unified file reader.
func (s *Source) OpenText(ctx context.Context, path string, explicit bool) (relation.TextFile, bool, bool, error) {
	if err := s.view.Validate(ctx); err != nil {
		return relation.TextFile{}, false, false, err
	}
	if tv, ok := s.view.(TextView); ok {
		return tv.OpenText(ctx, path, explicit)
	}
	// Fallback for in-memory test Views that do not implement TextView.
	files, err := s.view.Files(ctx, nil)
	if err != nil && !errors.Is(err, ErrInventoryPartial) {
		return relation.TextFile{}, false, false, err
	}
	for _, f := range files {
		if f.Path != path {
			continue
		}
		data, err := s.view.Read(ctx, f)
		if err != nil {
			if errors.Is(err, ErrOversized) {
				return relation.TextFile{}, false, false, nil
			}
			return relation.TextFile{}, false, false, err
		}
		if bytes.IndexByte(data, 0) >= 0 {
			return relation.TextFile{}, false, false, nil
		}
		version := f.Digest
		if version == "" {
			version = textfile.SHA256(data)
		}
		return relation.TextFile{
			Path:        f.Path,
			FileVersion: version,
			Reader:      io.NopCloser(bytes.NewReader(data)),
		}, true, false, nil
	}
	_ = strings.TrimSpace(path)
	return relation.TextFile{}, false, false, nil
}
