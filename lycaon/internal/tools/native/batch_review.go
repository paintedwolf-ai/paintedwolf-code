package native

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/tools"
)

// maxBatchPreviewBytes bounds the text one request shows. Further changes are
// identified by their size and content hash.
const maxBatchPreviewBytes = 1 << 20

var errReviewPending = errors.New("file change awaits the review of its batch")

// ReviewPathBatch asks once for every change of a call over several paths that
// needs a person, and returns the context the call then runs under. prepare runs
// the call's own work for each path in turn; it stops at the review, so nothing
// changes. A decline is given back at the turn of the change it answers, and the
// paths before it are handled as if each had been asked alone.
func ReviewPathBatch(ctx context.Context, tc tools.ToolContext, paths []string, prepare func(tools.ToolContext, string) error) tools.ToolContext {
	if len(paths) < 2 || tc.Files.FileChangeAsks == nil {
		return tc
	}
	var asked []tools.FileChange
	preparing := tc
	preparing.Effects.Presence = nil
	reached, shown := false, 0
	preparing.Files.FileChangeReview = func(ctx context.Context, changes []tools.FileChange) error {
		reached = true
		for _, change := range changes {
			asks, err := tc.Files.FileChangeAsks(ctx, change)
			if err != nil {
				return err
			}
			if !asks {
				continue
			}
			if shown += len(change.Preview.Before) + len(change.Preview.After); shown > maxBatchPreviewBytes {
				change.Preview.Before, change.Preview.After = "", ""
				if change.Preview.PreviewNote == "" {
					change.Preview.PreviewNote = tools.PreviewOmitted
				}
			}
			asked = append(asked, change)
		}
		return errReviewPending
	}
	for _, path := range paths {
		reached = false
		if err := prepare(preparing, path); err != nil && !(reached && errors.Is(err, errReviewPending)) {
			break
		}
	}
	if len(asked) < 2 {
		return tc
	}
	err := tc.ReviewFileChanges(ctx, asked...)
	if err == nil {
		return tc
	}
	review := tc.Files.FileChangeReview
	tc.Files.FileChangeReview = func(ctx context.Context, changes []tools.FileChange) error {
		for _, change := range changes {
			for _, declined := range asked {
				if change.Path == declined.Path && change.Kind == declined.Kind {
					return err
				}
			}
		}
		return review(ctx, changes)
	}
	return tc
}
