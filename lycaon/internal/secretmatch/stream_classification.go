package secretmatch

import "context"

// StreamChangedError refuses publication under a changed evidence revision.
type StreamChangedError struct{ Resource string }

func (e *StreamChangedError) Error() string { return e.Resource + " changed during stream screening" }

// BindClassifications reads the exceptions once for everything screened under
// the returned context. settle reads them again before that is released and
// refuses if one was withdrawn; an exception added meanwhile starts with the
// next reading.
func (m *Matcher) BindClassifications(ctx context.Context) (bound context.Context, settle func() error) {
	snapshot := m.ClassificationSnapshot(ctx)
	return m.WithClassifications(ctx, snapshot), func() error {
		if m.classificationWithdrawn(ctx, snapshot) {
			return &StreamChangedError{"classifications"}
		}
		return nil
	}
}
