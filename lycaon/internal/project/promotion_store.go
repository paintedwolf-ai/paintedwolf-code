package project

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/lycaon/lycaon/internal/timelayout"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/pkg/api"
)

var (
	ErrPromotionNotFound = errors.New("project promotion not found")
	ErrPromotionConflict = errors.New("project promotion already exists")
	ErrPromotionPhase    = errors.New("project promotion phase conflict")
)

// RootsChangedObserver is notified after a promotion commits with the root
// sets before and after the commit, so the session layer can kick sessions
// when the relabel from @Draft to the destination folder basename changes
// what the model addresses.
type RootsChangedObserver func(ctx context.Context, projectID string, before, after []projectroot.RootRef)

// SetRootsChangedObserver registers the promotion-commit observer.
func (r *SQLRegistry) SetRootsChangedObserver(observer RootsChangedObserver) {
	if r != nil {
		r.rootsChangedObserver = observer
	}
}

func clonePromotion(promotion *Promotion) *Promotion {
	if promotion == nil {
		return nil
	}
	out := *promotion
	return &out
}

func (r *SQLRegistry) CreatePromotion(
	ctx context.Context,
	projectID, destPath string,
	initGit bool,
) (*Promotion, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	folder, err := resolvePromotionDestination(destPath)
	if err != nil {
		return nil, err
	}
	p, err := r.createPromotionLocked(ctx, projectID, folder, initGit)
	if err == nil {
		r.notifyProjectEvents()
	}
	return p, err
}
func (r *SQLRegistry) createPromotionLocked(ctx context.Context, projectID, folder string, initGit bool) (*Promotion, error) {
	r.rootVarMu.Lock()
	defer r.rootVarMu.Unlock()
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	q := r.queries.WithTx(tx)
	p, err := loadProject(ctx, q, projectID)
	if err != nil {
		return nil, err
	}
	root, err := DraftPromotionRoot(p)
	if err != nil {
		return nil, err
	}
	stagePath, reservationPath := promotionPaths(projectID, folder)
	now := time.Now().UTC()
	if err := q.CreateProjectPromotion(ctx, db.CreateProjectPromotionParams{
		ProjectID:       projectID,
		RootID:          root.ID,
		SourcePath:      root.Path,
		DestinationPath: folder,
		StagePath:       stagePath,
		ReservationPath: reservationPath,
		InitGit:         boolToInt64(initGit),
		CreatedAt:       timelayout.Format(now),
		UpdatedAt:       timelayout.Format(now),
	}); err != nil {
		if db.IsUniqueConstraint(err) {
			return nil, ErrPromotionConflict
		}
		return nil, err
	}
	row, err := q.GetProjectPromotion(ctx, projectID)
	if err != nil {
		return nil, err
	}
	promotion, err := promotionFromRow(row)
	if err != nil {
		return nil, err
	}
	p.Promotion = promotion
	if err := r.enqueueProjectEventTx(ctx, tx, api.ProjectEventUpdated, p); err != nil {
		return nil, err
	}
	advance, err := r.advanceDatabaseEpoch(ctx, tx, root.ID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	advance()
	return promotion, nil
}

func (r *SQLRegistry) GetPromotion(ctx context.Context, projectID string) (*Promotion, error) {
	row, err := r.queries.GetProjectPromotion(ctx, projectID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: %s", ErrPromotionNotFound, projectID)
	}
	if err != nil {
		return nil, err
	}
	return promotionFromRow(row)
}

func (r *SQLRegistry) ListPromotions(ctx context.Context) ([]Promotion, error) {
	rows, err := r.queries.ListProjectPromotions(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Promotion, 0, len(rows))
	for _, row := range rows {
		promotion, parseErr := promotionFromRow(row)
		if parseErr != nil {
			return nil, parseErr
		}
		out = append(out, *promotion)
	}
	return out, nil
}

func (r *SQLRegistry) AdvancePromotion(
	ctx context.Context,
	projectID string,
	from, to PromotionPhase,
	sourceSHA256, manifestSHA256 string,
	recoveryCode PromotionRecoveryCode,
	lastError string,
) (*Promotion, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	q := r.queries.WithTx(tx)
	n, err := q.AdvanceProjectPromotion(ctx, db.AdvanceProjectPromotionParams{
		Phase:          string(to),
		SourceSha256:   strings.TrimSpace(sourceSHA256),
		ManifestSha256: strings.TrimSpace(manifestSHA256),
		RecoveryCode:   string(recoveryCode),
		LastError:      strings.TrimSpace(lastError),
		UpdatedAt:      timelayout.Format(time.Now().UTC()),
		ProjectID:      projectID,
		Phase_2:        string(from),
	})
	if err != nil {
		return nil, err
	}
	if n != 1 {
		return nil, ErrPromotionPhase
	}
	p, err := loadProject(ctx, q, projectID)
	if err != nil {
		return nil, err
	}
	if err := r.enqueueProjectEventTx(ctx, tx, api.ProjectEventUpdated, p); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	r.notifyProjectEvents()
	return clonePromotion(p.Promotion), nil
}

func (r *SQLRegistry) RecordPromotionDraftIdentity(ctx context.Context, projectID, identity string) error {
	trimmed := strings.TrimSpace(identity)
	if trimmed == "" {
		return ErrPromotionPhase
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := r.queries.WithTx(tx)
	n, err := q.RecordProjectPromotionDraftIdentity(ctx, db.RecordProjectPromotionDraftIdentityParams{
		DraftIdentity: trimmed,
		UpdatedAt:     timelayout.Format(time.Now().UTC()),
		ProjectID:     projectID,
	})
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrPromotionPhase
	}
	p, err := loadProject(ctx, q, projectID)
	if err != nil {
		return err
	}
	if err := r.enqueueProjectEventTx(ctx, tx, api.ProjectEventUpdated, p); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	r.notifyProjectEvents()
	return nil
}

func (r *SQLRegistry) MarkPromotionDraftMoved(ctx context.Context, projectID string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := r.queries.WithTx(tx)
	n, err := q.MarkProjectPromotionDraftMoved(ctx, db.MarkProjectPromotionDraftMovedParams{
		UpdatedAt: timelayout.Format(time.Now().UTC()),
		ProjectID: projectID,
	})
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrPromotionPhase
	}
	p, err := loadProject(ctx, q, projectID)
	if err != nil {
		return err
	}
	if err := r.enqueueProjectEventTx(ctx, tx, api.ProjectEventUpdated, p); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	r.notifyProjectEvents()
	return nil
}

func (r *SQLRegistry) CommitPromotion(ctx context.Context, projectID string) (*Project, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	pending, err := r.GetPromotion(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if pending == nil {
		return nil, ErrPromotionNotFound
	}
	unlock, err := LockAttachmentPaths(ctx, pending.DestinationPath)
	if err != nil {
		return nil, err
	}
	defer unlock()
	p, after, err := r.commitPromotionLocked(ctx, projectID, pending)
	if err != nil {
		return nil, err
	}
	r.notifyProjectEvents()
	if r.rootsChangedObserver != nil {
		r.rootsChangedObserver(ctx, projectID, RootRefsFrom(p), RootRefsFrom(after))
	}
	return after, nil
}

func (r *SQLRegistry) commitPromotionLocked(ctx context.Context, projectID string, pending *Promotion) (*Project, *Project, error) {
	r.rootVarMu.Lock()
	defer r.rootVarMu.Unlock()
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	q := r.queries.WithTx(tx)
	promotionRow, err := q.GetProjectPromotion(ctx, projectID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, fmt.Errorf("%w: %s", ErrPromotionNotFound, projectID)
	}
	if err != nil {
		return nil, nil, err
	}
	promotion, err := promotionFromRow(promotionRow)
	if err != nil {
		return nil, nil, err
	}
	if promotion.DestinationPath != pending.DestinationPath {
		return nil, nil, ErrPromotionPhase
	}
	if promotion.Phase != PromotionInstalled {
		return nil, nil, fmt.Errorf("%w: have %s want %s", ErrPromotionPhase, promotion.Phase, PromotionInstalled)
	}
	p, err := loadProject(ctx, q, projectID)
	if err != nil {
		return nil, nil, err
	}
	root, err := DraftPromotionRoot(p)
	if err != nil {
		return nil, nil, err
	}
	if root.ID != promotion.RootID || !SamePath(root.Path, promotion.SourcePath) {
		return nil, nil, ErrDraftRootInvariant
	}
	promotedLabel := deriveUniqueRootLabel(r.databaseLabelsLocked(projectID), promotion.DestinationPath)
	retired := r.assignmentReservedLocked(projectID)
	if root.Variable != "" && root.Label != promotedLabel {
		if retired == nil {
			retired = map[string]struct{}{}
		}
		retired[root.Variable] = struct{}{}
	}
	promotedVariable := AllocateRootVariable(promotedLabel, nil, retired)
	if err := q.PromoteProjectRoot(ctx, db.PromoteProjectRootParams{
		Path:      promotion.DestinationPath,
		Label:     promotedLabel,
		Variable:  promotedVariable,
		ID:        promotion.RootID,
		ProjectID: projectID,
	}); err != nil {
		return nil, nil, err
	}
	if err := q.BumpProjectRootsGeneration(ctx, projectID); err != nil {
		return nil, nil, err
	}
	if folderName := NameFromFolderPath(promotion.DestinationPath); folderName != "" {
		if _, err := tx.ExecContext(ctx, `
			UPDATE projects SET name = ?
			WHERE id = ? AND (name IS NULL OR TRIM(name) = '')
		`, db.NullString(folderName), projectID); err != nil {
			return nil, nil, err
		}
	}
	n, err := q.AdvanceProjectPromotion(ctx, db.AdvanceProjectPromotionParams{
		Phase:          string(PromotionCommitted),
		SourceSha256:   promotion.SourceSHA256,
		ManifestSha256: promotion.ManifestSHA256,
		UpdatedAt:      timelayout.Format(time.Now().UTC()),
		ProjectID:      projectID,
		Phase_2:        string(PromotionInstalled),
	})
	if err != nil {
		return nil, nil, err
	}
	if n != 1 {
		return nil, nil, ErrPromotionPhase
	}
	after, err := loadProject(ctx, q, projectID)
	if err != nil {
		return nil, nil, err
	}
	publish, err := r.recordDatabaseHistory(ctx, tx, p, after)
	if err != nil {
		return nil, nil, err
	}
	if err := r.enqueueProjectEventTx(ctx, tx, api.ProjectEventUpdated, after); err != nil {
		return nil, nil, err
	}
	advance, err := r.advanceDatabaseEpoch(ctx, tx, root.ID)
	if err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	publish()
	advance()
	if root.Variable != "" && root.Variable != promotedVariable {
		r.recordRetiredVariableLocked(projectID, root.Variable)
	}
	return p, after, nil
}

func (r *SQLRegistry) DeletePromotion(ctx context.Context, projectID string, residual *PromotionResidual) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := r.queries.WithTx(tx)
	row, err := q.GetProjectPromotion(ctx, projectID)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: %s", ErrPromotionNotFound, projectID)
	}
	if err != nil {
		return err
	}
	promotion, err := promotionFromRow(row)
	if err != nil {
		return err
	}
	if promotion.Phase != PromotionCommitted {
		return fmt.Errorf("%w: have %s want %s", ErrPromotionPhase, promotion.Phase, PromotionCommitted)
	}
	residualCode := ""
	residualPath := ""
	if residual != nil {
		residualCode = string(residual.Code)
		residualPath = strings.TrimSpace(residual.Path)
	}
	if err := q.SetProjectPromotionResidual(ctx, db.SetProjectPromotionResidualParams{
		PromotionResidualCode: residualCode,
		PromotionResidualPath: residualPath,
		ID:                    projectID,
	}); err != nil {
		return err
	}
	if err := q.DeleteProjectPromotion(ctx, projectID); err != nil {
		return err
	}
	p, err := loadProject(ctx, q, projectID)
	if err != nil {
		return err
	}
	if err := r.enqueueProjectEventTx(ctx, tx, api.ProjectEventUpdated, p); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	r.notifyProjectEvents()
	return nil
}

// ClearPromotionResidual clears persisted promotion residual facts only after
// verifying that the recorded residual path no longer exists on disk.
func (r *SQLRegistry) ClearPromotionResidual(ctx context.Context, projectID string) (*Project, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	p, err := r.Get(ctx, projectID)
	if err != nil {
		return nil, false, err
	}
	if p.Promotion != nil || p.PromotionResidual == nil {
		return p, false, nil
	}
	exists, err := promotionPathExists(p.PromotionResidual.Path)
	if err != nil {
		return p, false, fmt.Errorf("%w: %w", ErrPromotionResidualUnverified, err)
	}
	if exists {
		return p, false, nil
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()
	q := r.queries.WithTx(tx)
	current, err := loadProject(ctx, q, projectID)
	if err != nil {
		return nil, false, err
	}
	if current.Promotion != nil || current.PromotionResidual == nil {
		return current, false, nil
	}
	exists, err = promotionPathExists(current.PromotionResidual.Path)
	if err != nil {
		return current, false, fmt.Errorf("%w: %w", ErrPromotionResidualUnverified, err)
	}
	if exists {
		return current, false, nil
	}
	if err := q.SetProjectPromotionResidual(ctx, db.SetProjectPromotionResidualParams{
		PromotionResidualCode: "",
		PromotionResidualPath: "",
		ID:                    projectID,
	}); err != nil {
		return nil, false, err
	}
	after, err := loadProject(ctx, q, projectID)
	if err != nil {
		return nil, false, err
	}
	if err := r.enqueueProjectEventTx(ctx, tx, api.ProjectEventUpdated, after); err != nil {
		return nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	r.notifyProjectEvents()
	return after, true, nil
}

func (r *SQLRegistry) CancelPromotion(ctx context.Context, projectID string) (*Project, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	q := r.queries.WithTx(tx)
	n, err := q.CancelProjectPromotion(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if n != 1 {
		return nil, ErrPromotionPhase
	}
	p, err := loadProject(ctx, q, projectID)
	if err != nil {
		return nil, err
	}
	if err := r.enqueueProjectEventTx(ctx, tx, api.ProjectEventUpdated, p); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	r.notifyProjectEvents()
	return p, nil
}
