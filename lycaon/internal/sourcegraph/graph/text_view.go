package graph

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// ErrTextUnavailable reports that a View has no file text reader (for example
// a historical commit view), so text-table reads must be refused rather than
// returning a silent empty result.
var ErrTextUnavailable = errors.New("file text reader unavailable for this view")

// TextView is a capability on View for streaming file text through the host's
// single file reader without materializing the folder in memory.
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
	tv, ok := s.view.(TextView)
	if !ok {
		return nil, false, ErrTextUnavailable
	}
	return tv.ListTextPaths(ctx)
}

// OpenText opens one readable text file through the view's unified file reader.
func (s *Source) OpenText(ctx context.Context, path string, explicit bool) (relation.TextFile, bool, bool, error) {
	if err := s.view.Validate(ctx); err != nil {
		return relation.TextFile{}, false, false, err
	}
	tv, ok := s.view.(TextView)
	if !ok {
		return relation.TextFile{}, false, false, ErrTextUnavailable
	}
	return tv.OpenText(ctx, path, explicit)
}
