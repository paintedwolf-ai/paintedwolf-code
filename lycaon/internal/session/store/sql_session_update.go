package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
)

// SetPostureTx updates posture in the caller's transaction.
func (s *sqlSessions) SetPostureTx(ctx context.Context, tx *sql.Tx, sessionID string, posture api.SessionPosture) error {
	if tx == nil {
		return fmt.Errorf("posture transaction required")
	}
	_, err := s.core.queries.WithTx(tx).SetSessionPosture(ctx, db.SetSessionPostureParams{
		Posture: string(posture), UpdatedAt: timelayout.Format(time.Now().UTC()), ID: sessionID,
	})
	return err
}

// UpdateSession changes the stored session fields. fn runs inside the write
// transaction, so it must not use the database.
func (s *sqlSessions) UpdateSession(ctx context.Context, id string, fn func(*api.Session)) error {
	return updateSession(ctx, s.core, id, fn, nil, nil)
}

// UpdateSessionWith commits related state with the session update.
func (s *sqlSessions) UpdateSessionWith(ctx context.Context, id string, fn func(*api.Session), mutate func(*sql.Tx) error) error {
	return updateSession(ctx, s.core, id, fn, nil, mutate)
}

// SetSessionStatusEvent commits status and its observer notice together.
func (s *sqlSessions) SetSessionStatusEvent(
	ctx context.Context,
	id string,
	status api.SessionStatus,
	hostError *api.SessionHostError,
) error {
	return updateSession(ctx, s.core, id, func(sess *api.Session) {
		sess.Status = status
	}, hostError, nil)
}

func updateSession(
	ctx context.Context,
	s *sqlCore,
	id string,
	fn func(*api.Session),
	hostError *api.SessionHostError,
	mutate func(*sql.Tx) error,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	unlock := s.lockMutation(id)
	defer unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	qtx := s.queries.WithTx(tx)
	// The whole row is written back, and other transactions write single columns
	// of it, so the read must hold the write lock.
	row, err := qtx.GetSession(ctx, id)
	if db.IsNoRows(err) {
		return ErrSessionNotFound
	}
	if err != nil {
		return err
	}
	sess, err := sessionFromRow(row)
	if err != nil {
		return err
	}
	previousStatus := sess.Status
	fn(sess)
	if !api.CanTransitionSessionStatus(previousStatus, sess.Status) {
		return &SessionStatusTransitionError{From: previousStatus, To: sess.Status}
	}
	if sess.Status != api.SessionStatusIdle {
		sess.IdleDisposition = ""
	}
	sess.UpdatedAt = time.Now().UTC()
	if err := qtx.UpdateSession(ctx, db.UpdateSessionParams{
		ProjectID:            sess.ProjectID,
		Posture:              string(sess.Posture),
		AgentType:            db.NullString(sess.AgentType),
		ProviderID:           db.NullString(sess.ProviderID),
		Model:                db.NullString(sess.Model),
		Title:                db.NullString(sess.Title),
		Status:               string(sess.Status),
		IdleDisposition:      db.NullString(string(sess.IdleDisposition)),
		CompactionGeneration: int64(sess.CompactionGeneration),
		ArchivedAt:           db.NullTimePtr(sess.ArchivedAt),
		UpdatedAt:            timelayout.Format(sess.UpdatedAt),
		ID:                   id,
	}); err != nil {
		return err
	}
	if mutate != nil {
		if err := mutate(tx); err != nil {
			return err
		}
	}
	if err := enqueueSessionEventWithHostError(ctx, s, tx, sess, api.SessionEventActionUpdated, hostError); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.outbox.Notify()
	return nil
}

// UpdateTitleIfUnset reports whether it changed the title.
func (s *sqlSessions) UpdateTitleIfUnset(ctx context.Context, id, title string) (bool, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return false, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	core := s.core
	unlock := core.lockMutation(id)
	defer unlock()
	tx, err := core.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	qtx := core.queries.WithTx(tx)
	n, err := qtx.UpdateSessionTitleIfUnset(ctx, db.UpdateSessionTitleIfUnsetParams{
		Title:     db.NullString(title),
		UpdatedAt: timelayout.Format(time.Now().UTC()),
		ID:        id,
	})
	if err != nil {
		return false, err
	}
	if n == 0 {
		return false, nil
	}
	row, err := qtx.GetSession(ctx, id)
	if err != nil {
		return false, err
	}
	sess, err := sessionFromRow(row)
	if err != nil {
		return false, err
	}
	if err := enqueueSessionEvent(ctx, core, tx, sess, api.SessionEventActionUpdated); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	core.outbox.Notify()
	return true, nil
}

// SetSessionStatus updates session status.
func (s *sqlSessions) SetSessionStatus(ctx context.Context, id string, status api.SessionStatus) error {
	return s.UpdateSession(ctx, id, func(sess *api.Session) {
		sess.Status = status
	})
}

// SetSessionIdle commits idle together with how the turn ended.
func (s *sqlSessions) SetSessionIdle(ctx context.Context, id string, disposition api.SessionIdleDisposition) error {
	return s.UpdateSession(ctx, id, func(sess *api.Session) {
		sess.Status, sess.IdleDisposition = api.SessionStatusIdle, disposition
	})
}

// CommitReportIdle fences the eligibility read against concurrent session changes.
func CommitReportIdle(ctx context.Context, sessions SessionRepository, sessionID, runID string, guard PromotionVersionGuard, eligible func([]api.Message, string) (bool, error)) (bool, error) {
	q := db.New(sessions.DB())
	run, err := q.ActiveWorkflowRunBySession(ctx, guard.ProgressRootID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if run.ID != runID || run.Status != string(api.WorkflowRunStatusRunning) {
		return false, nil
	}
	seq, err := q.GetSessionTranscriptSeq(ctx, sessionID)
	if err != nil {
		return false, err
	}
	history, err := ReadMessages(ctx, q, sessionID)
	if err != nil {
		return false, err
	}
	ok, err := eligible(history, run.CurrentPhase)
	if err != nil || !ok {
		return false, err
	}
	var busy bool
	err = sessions.UpdateSessionWith(ctx, sessionID, func(sess *api.Session) {
		busy = sess.Status == api.SessionStatusBusy
		if busy {
			sess.Status, sess.IdleDisposition = api.SessionStatusIdle, api.SessionIdleDispositionCompleted
		}
	}, func(tx *sql.Tx) error {
		qtx := q.WithTx(tx)
		current, err := qtx.ActiveWorkflowRunBySession(ctx, guard.ProgressRootID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrStalePromotionVersion
		}
		if err != nil {
			return err
		}
		latest, err := qtx.GetSessionTranscriptSeq(ctx, sessionID)
		if err != nil {
			return err
		}
		if !busy || current.ID != run.ID || current.Status != run.Status || current.Revision != run.Revision ||
			current.CurrentPhase != run.CurrentPhase || latest != seq {
			return ErrStalePromotionVersion
		}
		return verifyPromotionVersionsTx(ctx, qtx, sessionID, guard)
	})
	if errors.Is(err, ErrStalePromotionVersion) {
		return false, nil
	}
	return err == nil, err
}

// sessionFromRow maps the shared session query shape.
func sessionFromRow(r db.GetSessionRow) (*api.Session, error) {
	sess := api.Session{
		ID:                   r.ID,
		Posture:              api.SessionPosture(r.Posture),
		CompactionGeneration: int(r.CompactionGeneration),
		Status:               api.SessionStatus(r.Status),
		IdleDisposition:      api.SessionIdleDisposition(db.StringFromNull(r.IdleDisposition)),
		Title:                db.StringFromNull(r.Title),
		ProjectID:            r.ProjectID,
		OwnerPersonID:        r.OwnerPersonID,
		WorkspaceRootID:      db.StringFromNull(r.WorkspaceRootID),
		AgentType:            db.StringFromNull(r.AgentType),
		ProviderID:           db.StringFromNull(r.ProviderID),
		Model:                db.StringFromNull(r.Model),
		ParentSessionID:      db.StringFromNull(r.ParentSessionID),
		RootSessionID:        r.RootSessionID,
		Mode:                 api.SessionMode(r.EffectiveMode),
		Started:              r.EffectiveStarted == 1,
	}
	var err error
	sess.CreatedAt, err = db.ParseTime(r.CreatedAt)
	if err != nil {
		return nil, err
	}
	sess.ActivityAt, err = db.ParseTime(r.ActivityAt)
	if err != nil {
		return nil, err
	}
	sess.UpdatedAt, err = db.ParseTime(r.UpdatedAt)
	if err != nil {
		return nil, err
	}
	sess.ArchivedAt, err = db.TimePtrFromNull(r.ArchivedAt)
	if err != nil {
		return nil, err
	}
	if r.PinRank.Valid {
		rank := int(r.PinRank.Int64)
		sess.PinRank = &rank
	}
	sess.SeenAt, err = db.TimePtrFromNull(r.SeenAt)
	if err != nil {
		return nil, err
	}
	return &sess, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
