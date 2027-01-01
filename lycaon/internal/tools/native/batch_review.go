package native

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/tools"
)

// maxBatchPreviewBytes bounds the text one request shows. Further changes are
// identified by their size and content hash.
const maxBatchPreviewBytes = 1 << 20

var errReviewPending = errors.New("file change awaits the review of its batch")

// ReviewBatch asks once for every change of a call in several steps that needs
// a person, and returns the context that carries the approved changes. A step
// makes one change, usually to one path. prepare runs the call's own work for
// each step in turn; it stops at the review, so nothing changes. The steps are
// one command to a person: a decline, or a rule that denies one of them, stops
// all of them before the first.
func ReviewBatch[S any](ctx context.Context, tc tools.ToolContext, steps []S, prepare func(tools.ToolContext, S) error) (context.Context, error) {
	if len(steps) < 2 || tc.Files.FileChangeAsks == nil {
		return ctx, nil
	}
	var display []tools.FileChange
	var matched []tools.FileChange
	var deniedErr error
	preparing := tc
	if ask := tc.Files.FileReadReview; ask != nil {
		// A step asks about a file it reads before it knows its change.
		preparing.Files.FileReadReview = func(ctx context.Context, approved []pathgrant.Path, reads tools.FileReads) error {
			err := ask(ctx, approved, reads)
			if err != nil {
				deniedErr = err
			}
			return err
		}
	}
	preparing.Effects.Presence = nil
	reached, shown := false, 0
	preparing.Files.FileChangeReview = func(ctx context.Context, changes []tools.FileChange) error {
		reached = true
		for _, change := range changes {
			asks, err := tc.Files.FileChangeAsks(ctx, change)
			if err != nil {
				deniedErr = err
				return err
			}
			if !asks {
				continue
			}
			orig := change
			if shown += len(change.Preview.Before) + len(change.Preview.After); shown > maxBatchPreviewBytes {
				change.Preview.Before, change.Preview.After = "", ""
				if change.Preview.PreviewNote == "" {
					change.Preview.PreviewNote = tools.PreviewOmitted
				}
			}
			display = append(display, change)
			matched = append(matched, orig)
		}
		return errReviewPending
	}
	for _, step := range steps {
		reached = false
		if err := prepare(preparing, step); err != nil && !(reached && errors.Is(err, errReviewPending)) {
			// The run itself meets any other failure, after the steps before it.
			break
		}
	}
	if deniedErr != nil {
		return ctx, deniedErr
	}
	if len(display) == 0 {
		return ctx, nil
	}
	if err := tc.ReviewFileChanges(ctx, display...); err != nil {
		return ctx, err
	}
	return tools.WithApprovedFileChanges(ctx, matched...), nil
}
