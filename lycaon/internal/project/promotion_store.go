package project

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/timelayout"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/fspath"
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

func resolveAndLockPromotionDestination(ctx context.Context, destPath string) (folder, identity string, unlock func(), err error) {
	folder, err = resolvePromotionDestination(destPath)
	if err != nil {
		return "", "", nil, err
	}
	unlock, err = LockAttachmentPaths(ctx, folder)
	if err != nil {
		return "", "", nil, err
	}
	folder, err = resolvePromotionDestination(folder)
	if err != nil {
		unlock()
		return "", "", nil, err
	}
	identity, err = fspath.EntryIdentity(folder)
	if err != nil {
		unlock()
		return "", "", nil, fmt.Errorf("identify promotion destination: %w", err)
	}
	return folder, identity, unlock, nil
}

func nextPromotionTimestamp(lock *folderLock) time.Time {
	now := time.Now().UTC()
	if !now.After(lock.lastPromotionAt) {
		now = lock.lastPromotionAt.Add(time.Nanosecond)
	}
	lock.lastPromotionAt = now
	return now
}

func (r *SQLRegistry) CreatePromotion(
	ctx context.Context,
	projectID, destPath string,
	initGit bool,
) (*Promotion, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	folder, destinationIdentity, unlock, err := resolveAndLockPromotionDestination(ctx, destPath)
	if err != nil {
		return nil, err
	}
	defer unlock()
	p, err := r.createPromotionLocked(ctx, projectID, folder, destinationIdentity, initGit)
	if err == nil {
		r.notifyProjectEvents()
	}
	return p, err
}
func (r *SQLRegistry) createPromotionLocked(ctx context.Context, projectID, folder, destinationIdentity string, initGit bool) (*Promotion, error) {
	lock := r.folders.acquire(projectID)
	defer lock.Unlock()
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	q := r.queries.WithTx(tx)
	p, err := r.loadProject(ctx, q, projectID)
	if err != nil {
		return nil, err
	}
	root, err := DraftPromotionRoot(p)
	if err != nil {
		return nil, err
	}
	stagePath, reservationPath := promotionPaths(projectID, folder)
	now := nextPromotionTimestamp(lock)
	if err := q.CreateProjectPromotion(ctx, db.CreateProjectPromotionParams{
		ProjectID:           projectID,
		RootID:              root.ID,
		SourcePath:          root.Path,
		DestinationPath:     folder,
		StagePath:           stagePath,
		ReservationPath:     reservationPath,
		InitGit:             boolToInt64(initGit),
		CreatedAt:           timelayout.Format(now),
		UpdatedAt:           timelayout.Format(now),
		DestinationIdentity: destinationIdentity,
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
	advance, err := r.databases.advanceEpoch(ctx, tx, root.ID)
	if err != nil {
		return nil, err
	}
	// An outcome left by an earlier promotion must not show on this one.
	r.SetPromotionOutcome(projectID, PromotionOutcome{})
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	advance()
	lock.changes.Add(1)
	return promotion, nil
}

// SetPromotionOutcome records how the project's last promotion run ended, so that
// the project does not claim to be saving.
func (r *SQLRegistry) SetPromotionOutcome(projectID string, outcome PromotionOutcome) {
	r.outcomes.set(projectID, outcome)
}

func (r *SQLRegistry) GetPromotion(ctx context.Context, projectID string) (*Promotion, error) {
	row, err := r.queries.GetProjectPromotion(ctx, projectID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: %s", ErrPromotionNotFound, projectID)
	}
	if err != nil {
		return nil, err
	}
	promotion, err := promotionFromRow(row)
	if err != nil {
		return nil, &UnreadableProjectError{ProjectID: projectID, Err: err}
	}
	return promotion, nil
}

// PromotingProjects names the projects with a stored promotion, also where the
// promotion itself cannot be read.
func (r *SQLRegistry) PromotingProjects(ctx context.Context) ([]string, error) {
	rows, err := r.queries.ListProjectPromotions(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.ProjectID)
	}
	return out, nil
}

func (r *SQLRegistry) AdvancePromotion(
	ctx context.Context,
	projectID string,
	from, to PromotionPhase,
	sourceSHA256, manifestSHA256 string,
	recoveryCode PromotionRecoveryCode,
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
	p, err := r.loadProject(ctx, q, projectID)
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

func (r *SQLRegistry) RequestPromotionCancel(ctx context.Context, projectID string) (*Promotion, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	q := r.queries.WithTx(tx)
	n, err := q.RequestProjectPromotionCancel(ctx, db.RequestProjectPromotionCancelParams{
		UpdatedAt: timelayout.Format(time.Now().UTC()),
		ProjectID: projectID,
	})
	if err != nil {
		return nil, err
	}
	if n != 1 {
		return nil, ErrPromotionPhase
	}
	p, err := r.loadProject(ctx, q, projectID)
	if err != nil {
		return nil, err
	}
	if p.Promotion != nil {
		p.Promotion.Outcome = PromotionOutcome{}
	}
	if err := r.enqueueProjectEventTx(ctx, tx, api.ProjectEventUpdated, p); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	r.SetPromotionOutcome(projectID, PromotionOutcome{})
	r.notifyProjectEvents()
	return clonePromotion(p.Promotion), nil
}

func (r *SQLRegistry) RecordPromotionStop(
	ctx context.Context,
	projectID string,
	phase PromotionPhase,
	recoveryCode PromotionRecoveryCode,
) (*Promotion, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	q := r.queries.WithTx(tx)
	n, err := q.RecordProjectPromotionStop(ctx, db.RecordProjectPromotionStopParams{
		RecoveryCode: string(recoveryCode),
		UpdatedAt:    timelayout.Format(time.Now().UTC()),
		ProjectID:    projectID,
		Phase:        string(phase),
	})
	if err != nil {
		return nil, err
	}
	if n != 1 {
		return nil, ErrPromotionPhase
	}
	p, err := r.loadProject(ctx, q, projectID)
	if err != nil {
		return nil, err
	}
	if p.Promotion != nil {
		p.Promotion.Outcome = PromotionOutcome{}
	}
	if err := r.enqueueProjectEventTx(ctx, tx, api.ProjectEventUpdated, p); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	r.SetPromotionOutcome(projectID, PromotionOutcome{})
	r.notifyProjectEvents()
	return clonePromotion(p.Promotion), nil
}

func (r *SQLRegistry) CommitPromotion(ctx context.Context, projectID, destinationIdentity string) (*Project, error) {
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
	p, after, err := r.commitPromotionLocked(ctx, projectID, destinationIdentity, pending)
	if err != nil {
		return nil, err
	}
	r.notifyProjectEvents()
	if r.rootsChangedObserver != nil {
		r.rootsChangedObserver(ctx, projectID, RootRefsFrom(p), RootRefsFrom(after))
	}
	return after, nil
}

func (r *SQLRegistry) commitPromotionLocked(ctx context.Context, projectID, destinationIdentity string, pending *Promotion) (*Project, *Project, error) {
	lock := r.folders.acquire(projectID)
	defer lock.Unlock()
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
	if promotion.Phase != PromotionInstalled || promotion.CancelRequested {
		return nil, nil, fmt.Errorf("%w: have %s want %s", ErrPromotionPhase, promotion.Phase, PromotionInstalled)
	}
	p, err := r.loadProject(ctx, q, projectID)
	if err != nil {
		return nil, nil, err
	}
	r.nameChats(p)
	root, err := DraftPromotionRoot(p)
	if err != nil {
		return nil, nil, err
	}
	if root.ID != promotion.RootID || !SamePath(root.Path, promotion.SourcePath) {
		return nil, nil, ErrDraftRootInvariant
	}
	// Roots are held from here to the commit, so a removal cannot take the folder unseen.
	if identity, err := fspath.EntryIdentity(promotion.DestinationPath); err != nil || identity != destinationIdentity {
		return nil, nil, errors.Join(fmt.Errorf("installed workspace changed before commit"), err)
	}
	promotedLabel := deriveUniqueRootLabel(r.databases.labels(projectID), promotion.DestinationPath)
	retired := r.assignmentReserved(projectID)
	if root.Variable != "" && root.Label != promotedLabel {
		if retired == nil {
			retired = map[string]struct{}{}
		}
		retired[root.Variable] = struct{}{}
	}
	promotedVariable := AllocateRootVariable(promotedLabel, nil, retired)
	if err := applyCommittedPromotionTx(ctx, tx, q, projectID, promotion, promotedLabel, promotedVariable, destinationIdentity); err != nil {
		return nil, nil, err
	}
	after, err := r.loadProject(ctx, q, projectID)
	if err != nil {
		return nil, nil, err
	}
	publish, err := r.databases.record(ctx, q, p, after)
	if err != nil {
		return nil, nil, err
	}
	if err := r.enqueueProjectEventTx(ctx, tx, api.ProjectEventUpdated, after); err != nil {
		return nil, nil, err
	}
	advance, err := r.databases.advanceEpoch(ctx, tx, root.ID)
	if err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	publish()
	advance()
	lock.changes.Add(1)
	if root.Variable != "" && root.Variable != promotedVariable {
		r.retired.record(projectID, root.Variable)
	}
	return p, after, nil
}

func applyCommittedPromotionTx(
	ctx context.Context,
	tx *sql.Tx,
	q *db.Queries,
	projectID string,
	promotion *Promotion,
	promotedLabel, promotedVariable, destinationIdentity string,
) error {
	if err := q.PromoteProjectRoot(ctx, db.PromoteProjectRootParams{
		Path:      promotion.DestinationPath,
		Label:     promotedLabel,
		Variable:  promotedVariable,
		ID:        promotion.RootID,
		ProjectID: projectID,
	}); err != nil {
		return err
	}
	if err := q.BumpProjectRootsGeneration(ctx, projectID); err != nil {
		return err
	}
	if folderName := NameFromFolderPath(promotion.DestinationPath); folderName != "" {
		if _, err := tx.ExecContext(ctx, `
			UPDATE projects SET name = ?
			WHERE id = ? AND (name IS NULL OR TRIM(name) = '')
		`, db.NullString(folderName), projectID); err != nil {
			return err
		}
	}
	n, err := q.CommitProjectPromotion(ctx, db.CommitProjectPromotionParams{
		DestinationIdentity: destinationIdentity,
		UpdatedAt:           timelayout.Format(time.Now().UTC()),
		ProjectID:           projectID,
	})
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrPromotionPhase
	}
	return nil
}

func (r *SQLRegistry) DeletePromotion(ctx context.Context, projectID string) error {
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
	if err := q.DeleteProjectPromotion(ctx, projectID); err != nil {
		return err
	}
	p, err := r.loadProject(ctx, q, projectID)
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
	p, err := r.loadProject(ctx, q, projectID)
	if err != nil {
		return nil, err
	}
	if err := r.enqueueProjectEventTx(ctx, tx, api.ProjectEventUpdated, p); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	r.SetPromotionOutcome(projectID, PromotionOutcome{})
	r.notifyProjectEvents()
	return p, nil
}
