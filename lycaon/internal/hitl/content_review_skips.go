package hitl

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
)

const contentReviewSkipDay = 24 * time.Hour

// ContentReviewTarget identifies one reviewed file of a project.
type ContentReviewTarget struct {
	// RootID is the attached folder holding the file. Without one, Path is absolute.
	RootID string `json:"root_id,omitempty"`
	Path   string `json:"path"`
}

// Same reports whether both name one file on a volume that folds case or not.
func (t ContentReviewTarget) Same(other ContentReviewTarget, foldsCase bool) bool {
	if t.Path == "" || t.RootID != other.RootID {
		return false
	}
	return t.Path == other.Path || (foldsCase && strings.EqualFold(t.Path, other.Path))
}

// ContentReviewSkip leaves one file out of the review settings until its end.
type ContentReviewSkip struct {
	ID string
	ContentReviewTarget
	// EndsAt is nil when the skip has no end.
	EndsAt *time.Time
}

func newContentReviewSkip(target ContentReviewTarget, duration api.ContentReviewSkipDuration, now time.Time) (*ContentReviewSkip, error) {
	if target.Path == "" {
		return nil, ErrContentApplySelectionInvalid
	}
	skip := &ContentReviewSkip{ID: uuid.NewString(), ContentReviewTarget: target}
	switch duration {
	case api.ContentReviewSkipDay:
		end := now.Add(contentReviewSkipDay)
		skip.EndsAt = &end
	case api.ContentReviewSkipAlways:
	default:
		return nil, ErrContentApplySelectionInvalid
	}
	return skip, nil
}

func storeContentReviewSkipTx(ctx context.Context, q *db.Queries, projectID string, skip ContentReviewSkip, now time.Time) error {
	if err := q.ClearContentReviewSkip(ctx, db.ClearContentReviewSkipParams{
		ProjectID: projectID, RootID: skip.RootID, Path: skip.Path, Now: timelayout.Format(now),
	}); err != nil {
		return fmt.Errorf("replace content review skip: %w", err)
	}
	row := db.InsertContentReviewSkipParams{
		ID: skip.ID, ProjectID: projectID, RootID: db.NullString(skip.RootID), Path: skip.Path,
	}
	if skip.EndsAt != nil {
		row.EndsAt = db.NullString(timelayout.Format(*skip.EndsAt))
	}
	if err := q.InsertContentReviewSkip(ctx, row); err != nil {
		return fmt.Errorf("store content review skip: %w", err)
	}
	return nil
}

// ContentReviewSkips reads and removes the skips that approvals stored.
type ContentReviewSkips struct{ queries *db.Queries }

// NewContentReviewSkips uses database for the skips of every project.
func NewContentReviewSkips(database db.Handle) *ContentReviewSkips {
	return &ContentReviewSkips{queries: db.New(database)}
}

// List returns the project's skips that have not ended at now.
func (s *ContentReviewSkips) List(ctx context.Context, projectID string, now time.Time) ([]ContentReviewSkip, error) {
	rows, err := s.queries.ListContentReviewSkips(ctx, db.ListContentReviewSkipsParams{ProjectID: projectID, Now: timelayout.Format(now)})
	if err != nil {
		return nil, fmt.Errorf("list content review skips: %w", err)
	}
	out := make([]ContentReviewSkip, 0, len(rows))
	for _, row := range rows {
		skip := ContentReviewSkip{ID: row.ID, ContentReviewTarget: ContentReviewTarget{RootID: row.RootID, Path: row.Path}}
		if row.EndsAt.Valid {
			end, err := time.Parse(timelayout.Layout, row.EndsAt.String)
			if err != nil {
				return nil, fmt.Errorf("content review skip %s end: %w", row.ID, err)
			}
			skip.EndsAt = &end
		}
		out = append(out, skip)
	}
	return out, nil
}

// Remove makes the file ask for review again. Removing a skip twice is no error.
func (s *ContentReviewSkips) Remove(ctx context.Context, projectID, id string) error {
	if err := s.queries.DeleteContentReviewSkip(ctx, db.DeleteContentReviewSkipParams{ProjectID: projectID, ID: id}); err != nil {
		return fmt.Errorf("remove content review skip: %w", err)
	}
	return nil
}
