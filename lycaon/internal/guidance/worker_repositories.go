package guidance

import (
	"context"
	"errors"
	"strings"
)

// WorkerRepositories is what a worker's result or its landing says of Git besides the files.
type WorkerRepositories struct {
	// Landed tells a landing from a result that still waits for one.
	Landed bool
	// Missing are commits that the landed history names and the project does not have.
	Missing []MissingCommit
	// Kept are repositories that the project does not have. Before the landing they have no folder.
	Kept []KeptRepository
	// Unsaved are the worker's own repositories that only its files have, in Folder if that can be read.
	Unsaved []UnsavedRepository
	Folder  string
	// Unread is a result whose repositories could not be read.
	Unread bool
}

// MissingCommit is a commit by the repository that lacks it.
type MissingCommit struct{ Repository, Commit string }

// KeptRepository is a repository by its place in the worker's files, and the folder that can be cloned.
type KeptRepository struct{ Path, Folder string }

// UnsavedRepository is a repository, or a folder with several, by its place in the worker's files. Reason
// is a privategit.UnsavedReason.
type UnsavedRepository struct{ Path, Reason string }

// maxListedRepositories bounds each list, so that the text stays short whatever a worker made.
const maxListedRepositories = 20

// RenderWorkerRepositories says where commits are that the project does not get with the files. It is
// empty when there are none. With an error the text may still have their numbers.
func RenderWorkerRepositories(ctx context.Context, in WorkerRepositories) (string, error) {
	if len(in.Missing)+len(in.Kept)+len(in.Unsaved) == 0 && !in.Unread {
		return "", nil
	}
	missing, moreMissing := listed(in.Missing, func(m MissingCommit) map[string]any {
		return map[string]any{"repository": m.Repository, "commit": m.Commit}
	})
	kept, moreKept := listed(in.Kept, func(k KeptRepository) map[string]any {
		return map[string]any{"path": k.Path, "folder": k.Folder}
	})
	unsaved, moreUnsaved := listed(in.Unsaved, func(u UnsavedRepository) map[string]any {
		return map[string]any{"path": u.Path, "reason": u.Reason}
	})
	text, err := RenderGuidance(ctx, "enrich/worker-repositories", map[string]any{
		"landed": in.Landed, "folder": in.Folder, "unread": in.Unread,
		"missing": missing, "more_missing": moreMissing,
		"kept": kept, "more_kept": moreKept,
		"unsaved": unsaved, "more_unsaved": moreUnsaved,
	})
	if err != nil {
		// The list is lost, but not that there is one.
		short, shortErr := RenderGuidance(ctx, "enrich/worker-repositories-unlisted", map[string]any{
			"landed": in.Landed, "unread": in.Unread, "missing": len(in.Missing), "kept": len(in.Kept), "unsaved": len(in.Unsaved),
		})
		return strings.TrimSpace(short), errors.Join(err, shortErr)
	}
	return strings.TrimSpace(text), nil
}

func listed[T any](in []T, row func(T) map[string]any) (rows []map[string]any, more int) {
	for i, item := range in {
		if i == maxListedRepositories {
			return rows, len(in) - i
		}
		rows = append(rows, row(item))
	}
	return rows, 0
}
