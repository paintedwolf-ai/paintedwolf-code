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

// ReviewBatch asks once for every change of a call in several steps that needs
// a person, and returns the context the call then runs under. A step makes one
// change, usually to one path. prepare runs the call's own work for each step in
// turn; it stops at the review, so nothing changes. A decline is given back at
// the turn of the change it answers, and the steps before it are handled as if
// each had been asked alone.
func ReviewBatch[S any](ctx context.Context, tc tools.ToolContext, steps []S, prepare func(tools.ToolContext, S) error) tools.ToolContext {
	if len(steps) < 2 || tc.Files.FileChangeAsks == nil {
		return tc
	}
	var display []tools.FileChange
	var matched []tools.FileChange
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
			break
		}
	}
	if len(display) < 2 {
		return tc
	}
	err := tc.ReviewFileChanges(ctx, display...)
	if err == nil {
		return tc
	}
	review := tc.Files.FileChangeReview
	tc.Files.FileChangeReview = func(ctx context.Context, changes []tools.FileChange) error {
		for _, change := range changes {
			for _, declined := range matched {
				if change.Matches(declined) {
					return err
				}
			}
		}
		return review(ctx, changes)
	}
	return tc
}

// ReviewCoupledBatch asks once for every change of a coupled multi-step
// replacement (such as gzip publishing output and removing its source) before
// any step commits, returning a context carrying the exact approved changes.
// Even a single asked change or a rule denial stops the replacement before its
// first step publishes.
func ReviewCoupledBatch[S any](ctx context.Context, tc tools.ToolContext, steps []S, prepare func(tools.ToolContext, S) error) (context.Context, error) {
	if len(steps) < 2 || tc.Files.FileChangeAsks == nil {
		return ctx, nil
	}
	var display []tools.FileChange
	var matched []tools.FileChange
	var deniedErr error
	preparing := tc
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
