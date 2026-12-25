package tools

import (
	"context"

	"github.com/lycaon/lycaon/internal/pathgrant"
)

// FileReadReviewer asks a person's path rules about files that are open but not
// read yet. approved is the file access of the caller that opened them.
type FileReadReviewer func(ctx context.Context, approved []pathgrant.Path, paths []string) error

// ReviewFileReads authorizes reading files at the absolute paths the host
// reached. Files that belong to one step are asked together.
func (tc ToolContext) ReviewFileReads(ctx context.Context, paths ...string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if tc.Files.FileReadReview == nil || len(paths) == 0 {
		return nil
	}
	if err := tc.Files.FileReadReview(ctx, tc.Files.ApprovedFileAccess, paths); err != nil {
		return err
	}
	return ctx.Err()
}
