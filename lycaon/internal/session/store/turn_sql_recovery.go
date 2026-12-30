package store

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/timelayout"
)

// FinishTurn atomically settles the active attempt and turn head.
func (t *sqlTurns) FinishTurn(ctx context.Context, turnID, attemptID string, status TurnStatus, finalOutputID, resultJSON, failure string) (Turn, error) {
	var turn Turn
	err := finishTurnSQL(ctx, t.core, turnID, attemptID, status, false, finalOutputID, resultJSON, failure, "", &turn)
	if err != nil {
		return Turn{}, err
	}
	return turn, nil
}

// SettleTurnWithHandoff records a terminal outcome and, for host-interrupted
// turns, whether the host paused the turn for automatic continuation.
func (t *sqlTurns) SettleTurnWithHandoff(ctx context.Context, turnID, attemptID string, status TurnStatus, continuationHandoff bool, finalOutputID, resultJSON, failure string, stoppedBy TurnStop) error {
	lease, err := acquireTurnStorage(ctx)
	if err != nil {
		return err
	}
	defer lease.Release()
	return finishTurnSQL(ctx, t.core, turnID, attemptID, status, continuationHandoff, finalOutputID, resultJSON, failure, stoppedBy, nil)
}

// SettleTurn records a terminal outcome without opening protected prompt content.
func (t *sqlTurns) SettleTurn(ctx context.Context, turnID, attemptID string, status TurnStatus, finalOutputID, resultJSON, failure string, stoppedBy TurnStop) error {
	return t.SettleTurnWithHandoff(ctx, turnID, attemptID, status, false, finalOutputID, resultJSON, failure, stoppedBy)
}

func finishTurnSQL(ctx context.Context, s *sqlCore, turnID, attemptID string, status TurnStatus, continuationHandoff bool, finalOutputID, resultJSON, failure string, stoppedBy TurnStop, readback *Turn) error {
	if status != TurnStatusComplete && status != TurnStatusFailed && status != TurnStatusInterrupted {
		return fmt.Errorf("invalid terminal turn status %q", status)
	}
	var handoff int64
	if status == TurnStatusInterrupted && continuationHandoff {
		handoff = 1
	}
	now := time.Now().UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	finishedAt := timelayout.Format(now)
	rows, err := q.FinishTurnAttempt(ctx, db.FinishTurnAttemptParams{
		Status: string(status), Error: failure, UpdatedAt: finishedAt,
		CompletedAt: db.NullString(finishedAt), ID: attemptID, TurnID: turnID,
	})
	if err != nil {
		return err
	}
	if rows != 1 {
		return fmt.Errorf("turn attempt claim lost: %s", attemptID)
	}
	rows, err = q.FinishTurnHead(ctx, db.FinishTurnHeadParams{
		Status: string(status), ContinuationHandoff: handoff,
		FinalOutputID: finalOutputID, ResultJson: resultJSON,
		Error: failure, UpdatedAt: finishedAt, CompletedAt: db.NullString(finishedAt),
		StoppedBy: string(stoppedBy), ID: turnID, ActiveAttemptID: db.NullString(attemptID),
	})
	if err != nil {
		return err
	}
	if rows != 1 {
		return fmt.Errorf("turn head claim lost: %s", turnID)
	}
	if readback != nil {
		row, err := q.GetTurn(ctx, turnID)
		if err != nil {
			return err
		}
		*readback, err = s.turnFromDB(ctx, row)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

// RecoverTurns fences attempts abandoned by process loss and marks the turns that
// run again.
func (t *sqlTurns) RecoverTurns(ctx context.Context) ([]Turn, error) {
	return recoverTurnsSQL(ctx, t.core)
}

func recoverTurnsSQL(ctx context.Context, s *sqlCore) ([]Turn, error) {
	now := time.Now().UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	recoveredAt := timelayout.Format(now)
	timestamp := db.NullString(recoveredAt)
	if err := interruptUnpublishedAttempts(ctx, q, "", recoveredAt); err != nil {
		return nil, err
	}
	if err := q.CompleteFinalizingTurns(ctx, db.CompleteFinalizingTurnsParams{
		UpdatedAt: recoveredAt, CompletedAt: timestamp,
	}); err != nil {
		return nil, err
	}
	if err := q.CompleteFinalizingTurnAttempts(ctx, db.CompleteFinalizingTurnAttemptsParams{
		UpdatedAt: recoveredAt, CompletedAt: timestamp,
	}); err != nil {
		return nil, err
	}
	if err := q.CloseSubmissionsOfEndedTurns(ctx, timestamp); err != nil {
		return nil, err
	}
	if err := q.InterruptRunningTurnAttempts(ctx, db.InterruptRunningTurnAttemptsParams{
		UpdatedAt: recoveredAt, CompletedAt: timestamp,
	}); err != nil {
		return nil, err
	}
	if err := q.RecoverRunningTurns(ctx, db.RecoverRunningTurnsParams{
		UpdatedAt: recoveredAt, CompletedAt: timestamp,
	}); err != nil {
		return nil, err
	}
	rows, err := q.ListRecoveringTurns(ctx)
	if err != nil {
		return nil, err
	}
	var out []Turn
	for _, row := range rows {
		turn, convertErr := s.turnFromDB(ctx, row)
		if convertErr != nil {
			return nil, convertErr
		}
		out = append(out, turn)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

// RecoverTurnsForSession fences one session while other sessions remain active.
func (t *sqlTurns) RecoverTurnsForSession(ctx context.Context, sessionID string) ([]Turn, error) {
	return recoverTurnsForSessionSQL(ctx, t.core, sessionID)
}

func recoverTurnsForSessionSQL(ctx context.Context, s *sqlCore, sessionID string) ([]Turn, error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, fmt.Errorf("session id required")
	}
	now := time.Now().UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	recoveredAt := timelayout.Format(now)
	timestamp := db.NullString(recoveredAt)
	if err := interruptUnpublishedAttempts(ctx, q, sessionID, recoveredAt); err != nil {
		return nil, err
	}
	if err := q.CompleteFinalizingTurnsForSession(ctx, db.CompleteFinalizingTurnsForSessionParams{
		UpdatedAt: recoveredAt, CompletedAt: timestamp, SessionID: sessionID,
	}); err != nil {
		return nil, err
	}
	if err := q.CompleteFinalizingTurnAttemptsForSession(ctx, db.CompleteFinalizingTurnAttemptsForSessionParams{
		UpdatedAt: recoveredAt, CompletedAt: timestamp, SessionID: sessionID,
	}); err != nil {
		return nil, err
	}
	if err := q.CloseSubmissionsOfEndedTurnsForSession(ctx, db.CloseSubmissionsOfEndedTurnsForSessionParams{
		CompletedAt: timestamp, SessionID: sessionID,
	}); err != nil {
		return nil, err
	}
	if err := q.InterruptRunningTurnAttemptsForSession(ctx, db.InterruptRunningTurnAttemptsForSessionParams{
		UpdatedAt: recoveredAt, CompletedAt: timestamp, SessionID: sessionID,
	}); err != nil {
		return nil, err
	}
	if err := q.RecoverRunningTurnsForSession(ctx, db.RecoverRunningTurnsForSessionParams{
		UpdatedAt: recoveredAt, CompletedAt: timestamp, SessionID: sessionID,
	}); err != nil {
		return nil, err
	}
	rows, err := q.ListRecoveringTurnsForSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	var out []Turn
	for _, row := range rows {
		turn, convertErr := s.turnFromDB(ctx, row)
		if convertErr != nil {
			return nil, convertErr
		}
		out = append(out, turn)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *sqlCore) turnFromDB(ctx context.Context, row db.Turns) (Turn, error) {
	opened, err := s.openJournal(ctx, "turn", row.ID, row.ProjectID, row.SessionID, row.InputJson)
	if err != nil {
		return Turn{}, err
	}
	out := Turn{
		ID: row.ID, SessionID: row.SessionID, ProjectID: row.ProjectID,
		Origin: TurnOrigin(row.Origin), InputJSON: opened, Status: TurnStatus(row.Status),
		ContinuationHandoff: row.ContinuationHandoff > 0,
		Revision:            row.Revision, ActiveAttemptID: row.ActiveAttemptID.String,
		FinalOutputID: row.FinalOutputID.String, ResultJSON: row.ResultJson.String, Error: row.Error,
	}
	out.CreatedAt, err = db.ParseTime(row.CreatedAt)
	if err != nil {
		return Turn{}, err
	}
	out.UpdatedAt, err = db.ParseTime(row.UpdatedAt)
	if err != nil {
		return Turn{}, err
	}
	out.ProgressedAt, err = db.ParseTime(row.ProgressedAt)
	if err != nil {
		return Turn{}, err
	}
	if row.CompletedAt.Valid {
		parsed, parseErr := db.ParseTime(row.CompletedAt.String)
		if parseErr != nil {
			return Turn{}, parseErr
		}
		out.CompletedAt = &parsed
	}
	return out, nil
}

func validTurnOrigin(origin TurnOrigin) bool {
	switch origin {
	case TurnOriginUser, TurnOriginLoopWake, TurnOriginWorker, TurnOriginWorkerCloseout, TurnOriginGroundingRetry:
		return true
	default:
		return false
	}
}

func validTurnPhase(phase TurnPhase) bool {
	switch phase {
	case TurnPhasePreparing, TurnPhaseModel, TurnPhaseTools, TurnPhaseDecision, TurnPhaseFinalizing, TurnPhaseComplete:
		return true
	default:
		return false
	}
}

// interruptUnpublishedAttempts fences execution receipts while recovering a
// session. Recovery announces the session's interrupted-idle transition after
// commit.
func interruptUnpublishedAttempts(ctx context.Context, q *db.Queries, sessionID, stamp string) error {
	rows, err := q.ListUnpublishedTurnAttempts(ctx, sessionID)
	if err != nil {
		return err
	}
	for _, r := range rows {
		reason := "Turn interrupted; the model output outcome is unconfirmed."
		if r.ProviderCompleted != 0 {
			reason = "The provider completed, but its output was not durably published."
		}
		n, err := q.InterruptUnpublishedAttempt(ctx, db.InterruptUnpublishedAttemptParams{Reason: reason, Stamp: stamp, AttemptID: r.AttemptID, TurnID: r.TurnID})
		if err != nil {
			return err
		}
		if n != 1 {
			return fmt.Errorf("unpublished attempt claim lost: %s", r.AttemptID)
		}
		aid := db.NullString(r.AttemptID)
		n, err = q.InterruptUnpublishedTurn(ctx, db.InterruptUnpublishedTurnParams{Reason: reason, Stamp: stamp, AttemptID: aid, TurnID: r.TurnID})
		if err != nil {
			return err
		}
		if n != 1 {
			return fmt.Errorf("unpublished turn claim lost: %s", r.TurnID)
		}
		if err := q.InterruptUnpublishedSubmissions(ctx, db.InterruptUnpublishedSubmissionsParams{Reason: reason, Stamp: db.NullString(stamp), AttemptID: aid, TurnID: r.TurnID}); err != nil {
			return err
		}
	}
	return nil
}
