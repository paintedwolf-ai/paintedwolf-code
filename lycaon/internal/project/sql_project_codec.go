package project

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/db"
)

func projectFromListRow(row db.ListProjectsRow, rootRows []db.ProjectRoots) (*Project, error) {
	return projectFromStatsFields(
		row.ID,
		row.Name,
		row.LastOpenedAt,
		row.CreatedAt,
		row.RootsGeneration,
		row.Starred,
		row.CoverArtifactID,
		row.CoverRootSessionID,
		row.CoverSource,
		row.CoverUpdatedAt,
		row.TrustEnabled,
		row.TrustReadBaseline,
		row.SessionCount,
		row.LastActivityAt,
		rootRows,
	)
}

func projectFromGetStatsRow(row db.GetProjectWithStatsRow, rootRows []db.ProjectRoots) (*Project, error) {
	return projectFromStatsFields(
		row.ID,
		row.Name,
		row.LastOpenedAt,
		row.CreatedAt,
		row.RootsGeneration,
		row.Starred,
		row.CoverArtifactID,
		row.CoverRootSessionID,
		row.CoverSource,
		row.CoverUpdatedAt,
		row.TrustEnabled,
		row.TrustReadBaseline,
		row.SessionCount,
		row.LastActivityAt,
		rootRows,
	)
}

// projectFromStatsFields returns what it could read beside the error of what it
// could not.
func projectFromStatsFields(
	id string,
	name sql.NullString,
	lastOpenedAt string,
	createdAt string,
	rootsGeneration int64,
	starred int64,
	coverArtifactID sql.NullString,
	coverRootSessionID sql.NullString,
	coverSource sql.NullString,
	coverUpdatedAt sql.NullString,
	trustEnabledRaw string,
	trustSeenRaw string,
	sessionCount int64,
	lastActivityRaw interface{},
	rootRows []db.ProjectRoots,
) (*Project, error) {
	var faults []error
	check := func(field string, err error) {
		if err != nil {
			faults = append(faults, fmt.Errorf("stored %s: %w", field, err))
		}
	}
	lastOpened, err := db.ParseTime(lastOpenedAt)
	check("last_opened_at", err)
	created, err := db.ParseTime(createdAt)
	check("created_at", err)
	lastActivity, err := parseOptionalActivityAt(lastActivityRaw)
	check("last activity", err)
	roots, err := rootsFromRows(rootRows)
	check("folders", err)
	isDraft := len(roots) == 1 && roots[0].Kind == RootKindDraft
	trustEnabled, err := decodeTrustEnabled(trustEnabledRaw)
	check("trust", err)
	trustSeen, err := decodeTrustSeen(trustSeenRaw)
	check("trust", err)
	var coverAt *time.Time
	if coverUpdatedAt.Valid && strings.TrimSpace(coverUpdatedAt.String) != "" {
		t, err := db.ParseTime(coverUpdatedAt.String)
		check("cover_updated_at", err)
		if err == nil {
			coverAt = &t
		}
	}
	return &Project{
		ID:                 id,
		Name:               db.StringFromNull(name),
		Roots:              roots,
		RootsGeneration:    int(rootsGeneration),
		SessionCount:       int(sessionCount),
		Starred:            starred != 0,
		IsDraft:            isDraft,
		CoverArtifactID:    db.StringFromNull(coverArtifactID),
		CoverRootSessionID: db.StringFromNull(coverRootSessionID),
		CoverSource:        db.StringFromNull(coverSource),
		CoverUpdatedAt:     coverAt,
		TrustEnabled:       trustEnabled,
		TrustSeen:          trustSeen,
		LastActivityAt:     lastActivity,
		LastOpenedAt:       lastOpened,
		CreatedAt:          created,
	}, errors.Join(faults...)
}

func parseOptionalActivityAt(raw interface{}) (*time.Time, error) {
	if raw == nil {
		return nil, nil
	}
	switch v := raw.(type) {
	case string:
		if strings.TrimSpace(v) == "" {
			return nil, nil
		}
		t, err := db.ParseTime(v)
		if err != nil {
			return nil, err
		}
		return &t, nil
	case []byte:
		if len(v) == 0 {
			return nil, nil
		}
		t, err := db.ParseTime(string(v))
		if err != nil {
			return nil, err
		}
		return &t, nil
	default:
		return nil, nil
	}
}

func (r *SQLRegistry) loadProject(ctx context.Context, q *db.Queries, id string) (*Project, error) {
	return r.loadProjectRecord(ctx, q, id, false)
}

func (r *SQLRegistry) loadProjectForRemoval(ctx context.Context, q *db.Queries, id string) (*Project, error) {
	return r.loadProjectRecord(ctx, q, id, true)
}

func (r *SQLRegistry) loadProjectRecord(ctx context.Context, q *db.Queries, id string, allowPartialRemoval bool) (*Project, error) {
	row, err := q.GetProjectWithStats(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
		}
		return nil, err
	}
	roots, err := q.ListProjectRoots(ctx, id)
	if err != nil {
		return nil, err
	}
	p, unread := projectFromGetStatsRow(row, roots)
	outsideID, err := q.GetProjectOutsideRootID(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			if !allowPartialRemoval {
				return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
			}
			outsideID = ""
		} else {
			return nil, fmt.Errorf("project outside namespace: %w", err)
		}
	}
	p.Outside = outsideRoot(p.ID, outsideID, p.CreatedAt)
	if promotionRow, promotionErr := q.GetProjectPromotion(ctx, id); promotionErr == nil {
		p.Promotion, err = promotionFromRow(promotionRow)
		unread = errors.Join(unread, err)
		p.Promotion.Outcome = r.outcomes.of(p.Promotion)
	} else if !errors.Is(promotionErr, sql.ErrNoRows) {
		return nil, promotionErr
	}
	if err := errors.Join(unread, ValidateLifecycle(p)); err != nil {
		if !allowPartialRemoval {
			return nil, &UnreadableProjectError{ProjectID: id, Err: err}
		}
		p.Fault = err.Error()
	}
	return p, nil
}

var promotionIDNamespace = uuid.MustParse("6a5c1d70-3b2a-4c8d-9e1f-2a4b6c8d0e1f")

func promotionIDFor(projectID, createdAt string) string {
	return uuid.NewSHA1(promotionIDNamespace, []byte(projectID+"\x00"+createdAt)).String()
}

// promotionFromRow returns the promotion also when it cannot read its dates.
func promotionFromRow(row db.ProjectPromotions) (*Promotion, error) {
	createdAt, createdErr := db.ParseTime(row.CreatedAt)
	updatedAt, updatedErr := db.ParseTime(row.UpdatedAt)
	err := errors.Join(createdErr, updatedErr)
	if err != nil {
		err = fmt.Errorf("stored promotion: %w", err)
	}
	return &Promotion{
		ID:                  promotionIDFor(row.ProjectID, row.CreatedAt),
		ProjectID:           row.ProjectID,
		RootID:              row.RootID,
		SourcePath:          row.SourcePath,
		DestinationPath:     row.DestinationPath,
		StagePath:           row.StagePath,
		ReservationPath:     row.ReservationPath,
		InitGit:             row.InitGit != 0,
		Phase:               PromotionPhase(row.Phase),
		SourceSHA256:        row.SourceSha256,
		ManifestSHA256:      row.ManifestSha256,
		DestinationIdentity: row.DestinationIdentity,
		CancelRequested:     row.CancelRequested != 0,
		RecoveryCode:        PromotionRecoveryCode(row.RecoveryCode),
		CreatedAt:           createdAt,
		UpdatedAt:           updatedAt,
	}, err
}

func boolToInt64(v bool) int64 {
	if v {
		return 1
	}
	return 0
}
