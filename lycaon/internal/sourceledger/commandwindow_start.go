package sourceledger

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/sourcesnapshot"
)

// StartNotRecordedError reports that the host could not store how the files
// looked before a command. A change the command makes could then not be undone.
type StartNotRecordedError struct{ Cause error }

func (e *StartNotRecordedError) Error() string {
	return "record the files before the command: " + e.Cause.Error()
}
func (e *StartNotRecordedError) Unwrap() error { return e.Cause }

// startFailure types a failed start of observation. An ended request, a spent
// time budget and a project file that moved on or cannot be read stay what they
// are: the host's stores work, and the window reports what it could not observe.
func startFailure(ctx context.Context, err error) error {
	var tree *sourcesnapshot.TreeError
	switch {
	case err == nil, ctx.Err() != nil, errors.As(err, &tree),
		errors.Is(err, context.DeadlineExceeded), errors.Is(err, sourcesnapshot.ErrContentUnavailable):
		return err
	}
	return &StartNotRecordedError{Cause: err}
}
