package toolhost

import (
	"context"
	"errors"
	"path/filepath"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/sourceparse"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// sourceReader opens the source for the reading that a request names. A request
// can outlast the command that made it, and is checked under its own reading.
type sourceReader func(ctx context.Context, snapshot string) (shell.Broker, error)

// Reopen the source after SQL commit. The graph validates the snapshot and
// binding set; the host independently acquires exact destination revisions.
func databaseReviews(tc tools.ToolContext, entry workspace.Entry, read sourceReader, revisions native.ExecutionRevisions, allow bool, tool string) (*workspace.Reviews, error) {
	var propose workspace.Propose
	if allow && !tc.Source.ReadOnly && !tc.Source.AskMode {
		propose = func(ctx context.Context, in relation.Intent) (_ relation.Preview, _ []string, proposalErr error) {
			broker, err := read(ctx, in.SnapshotID)
			if err != nil {
				return relation.Preview{}, nil, err
			}
			path := filepath.Join(projectpaths.DatabaseDir(tc), entry.Name)
			lease, err := broker.Open(ctx, path, true)
			if err != nil {
				return relation.Preview{}, nil, err
			}
			defer func() {
				if closeErr := lease.Close(); closeErr != nil {
					proposalErr = errors.Join(proposalErr, closeErr)
				}
			}()
			planner, ok := lease.Source.(relation.Planner)
			if !ok || lease.RootID != in.RootID {
				return relation.Preview{}, nil, workspace.ErrUnavailable
			}
			preview, err := planner.Preview(ctx, in)
			if err != nil || preview.Reason != "" {
				return preview, nil, err
			}
			bases, err := revisions.DatabaseBases(ctx, tc, entry, preview)
			var refused *workspace.SourceError
			if errors.As(err, &refused) {
				return relation.Preview{Reason: refused.Reason}, nil, nil
			}
			if err != nil {
				return relation.Preview{}, nil, err
			}
			return preview, bases, lease.Validate(ctx)
		}
	}
	reviews, err := tc.Host.Databases.Reviews(entry.Key, projectpaths.DatabaseBudget{Memory: revisions.Memory}, propose)
	if err != nil {
		return nil, err
	}
	if allow && !tc.Source.ReadOnly && !tc.Source.AskMode && tc.Source.SourceMutations != nil && tool != "" {
		reviews.WithPublish(revisions.PublishAgentDatabaseChanges(tc, entry, tool)).WithObserve(native.ObserveReviewedPublication(tc, entry))
	}
	return reviews, nil
}

// PersonDatabaseReviews opens a fresh graph view for a stored intent after
// the human review surface has verified ownership and resolved current rights.
// A review compares source alone, so it needs no authority over records.
func PersonDatabaseReviews(tc tools.ToolContext, entry workspace.Entry, revisions native.ExecutionRevisions) (*workspace.Reviews, error) {
	if revisions.Memory == nil || revisions.Boundary == nil || tc.Source.AskMode || tc.Source.ReadOnly {
		return nil, workspace.ErrUnavailable
	}
	return databaseReviews(tc, entry, func(ctx context.Context, snapshot string) (shell.Broker, error) {
		return sourceBroker(ctx, tc, revisions.Boundary, nil, revisions.Memory, tc.Host.Databases, sourceparse.New(), projectpaths.DatabaseBudget{Memory: revisions.Memory}, snapshot, false)
	}, revisions, true, "")
}
