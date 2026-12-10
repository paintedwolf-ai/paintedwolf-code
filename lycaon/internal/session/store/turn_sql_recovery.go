package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
)

// FinishTurn atomically settles the active attempt and turn head.
func (t *sqlTurns) FinishTurn(ctx context.Context, turnID, attemptID string, status TurnStatus, finalOutputID, resultJSON, failure string) (Turn, error) {
	var turn Turn
	err := finishTurnSQL(ctx, t.core, turnID, attemptID, status, finalOutputID, resultJSON, failure, false, &turn)
	if err != nil {
		return Turn{}, err
	}
	return turn, nil
}

// SettleTurn records a terminal outcome without opening protected prompt content.
func (t *sqlTurns) SettleTurn(ctx context.Context, turnID, attemptID string, status TurnStatus, finalOutputID, resultJSON, failure string) error {
	lease, err := acquireTurnStorage(ctx)
	if err != nil {
		return err
	}
	defer lease.Release()
	return finishTurnSQL(ctx, t.core, turnID, attemptID, status, finalOutputID, resultJSON, failure, false, nil)
}

func finishTurnSQL(ctx context.Context, s *sqlCore, turnID, attemptID string, status TurnStatus, finalOutputID, resultJSON, failure string, memoryInterrupted bool, readback *Turn) error {
	if status != TurnStatusComplete && status != TurnStatusFailed && status != TurnStatusInterrupted {
		return fmt.Errorf("invalid terminal turn status %q", status)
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
	if memoryInterrupted {
		resultJSON, err = appendPortableMemoryNotice(ctx, s, tx, q, turnID, attemptID)
		if err != nil {
			return err
		}
	}
	rows, err = q.FinishTurnHead(ctx, db.FinishTurnHeadParams{
		Status: string(status), FinalOutputID: finalOutputID, ResultJson: resultJSON,
		Error: failure, UpdatedAt: finishedAt, CompletedAt: db.NullString(finishedAt),
		ID: turnID, ActiveAttemptID: db.NullString(attemptID),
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
		*readback, err = s.turnFromDB(row)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

// RecoverTurns fences attempts abandoned by process loss.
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
	if err := q.CompleteSubmissionsForRecoveredTurns(ctx, timestamp); err != nil {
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
		turn, convertErr := s.turnFromDB(row)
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
	if err := q.CompleteSubmissionsForRecoveredTurnsForSession(ctx, db.CompleteSubmissionsForRecoveredTurnsForSessionParams{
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
		turn, convertErr := s.turnFromDB(row)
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

func (s *sqlCore) turnFromDB(row db.Turns) (Turn, error) {
	opened, err := s.openJournal("turn", row.ID, row.ProjectID, row.SessionID, row.InputJson)
	if err != nil {
		return Turn{}, err
	}
	out := Turn{
		ID: row.ID, SessionID: row.SessionID, ProjectID: row.ProjectID,
		Origin: TurnOrigin(row.Origin), InputJSON: opened, Status: TurnStatus(row.Status),
		Revision: row.Revision, ActiveAttemptID: row.ActiveAttemptID.String,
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
		if r.RecoveryClaimed != 0 {
			reason = "The host stopped during a reserved tool recovery. Check saved results before continuing."
		} else if r.ProviderCompleted != 0 {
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

// ClaimPortableRecovery reserves the only fresh portable recovery for this human turn.
func (t *sqlTurns) ClaimPortableRecovery(ctx context.Context, turnID, attemptID, callID string) (bool, error) {
	if turnID == "" || attemptID == "" || callID == "" {
		return false, nil
	}
	n, err := t.core.queries.ClaimPortableRecovery(ctx, db.ClaimPortableRecoveryParams{
		CallID: callID, TurnID: turnID, AttemptID: db.NullString(attemptID),
	})
	return n == 1, err
}

var ErrPortableRecoveryChanged = errors.New("portable recovery reservation or progress changed")

// LinkPortableReplacement fences the selected call before the ordinary tool path can execute it.
func (t *sqlTurns) LinkPortableReplacement(ctx context.Context, turnID, attemptID string, link *promptresult.PortableReplacement) error {
	if link == nil || link.ToolCallID == "" || link.Action == nil || link.Action.CallID == "" || (link.ProgressReceiptID == "") != (link.ProgressStamp == "") {
		return fmt.Errorf("incomplete portable replacement")
	}
	body, err := json.Marshal(link)
	if err != nil {
		return err
	}
	n, err := t.core.queries.LinkPortableReplacement(ctx, db.LinkPortableReplacementParams{TurnID: turnID, AttemptID: db.NullString(attemptID), CallID: link.OriginalCallID, Replacement: string(body), ProgressStamp: link.ProgressStamp})
	if err == nil && n != 1 {
		return ErrPortableRecoveryChanged
	}
	return err
}

// SettleMemoryInterruptedTurn records the provider failure and any confirmed tool
// receipt in one transaction. The transcript append publishes its ordinary outbox event.
func (t *sqlTurns) SettleMemoryInterruptedTurn(ctx context.Context, turnID, attemptID, failure string) error {
	lease, err := acquireTurnStorage(ctx)
	if err != nil {
		return err
	}
	defer lease.Release()
	if err := finishTurnSQL(ctx, t.core, turnID, attemptID, TurnStatusFailed, "", "", failure, true, nil); err != nil {
		return err
	}
	t.core.outbox.Notify()
	return nil
}

func appendPortableMemoryNotice(ctx context.Context, s *sqlCore, tx *sql.Tx, q *db.Queries, turnID, attemptID string) (string, error) {
	r, err := q.CompletedPortableFollowupReceipt(ctx, db.CompletedPortableFollowupReceiptParams{TurnID: turnID, AttemptID: db.NullString(attemptID), PortableTools: promptresult.PortableTools()})
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var result promptresult.Result
	if err := json.Unmarshal([]byte(r.ResultJson.String), &result); err != nil {
		return "", err
	}
	label := "The command ran."
	if r.ToolName == "python" {
		label = "The Python tool ran."
	}
	msg := api.Message{
		ID: uuid.NewString(), Role: api.MessageRoleAssistant, Origin: api.MessageOriginHost,
		Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierTrusted, Visibility: api.MessageVisibilityTranscript,
		Content: label + " There wasn’t enough available memory for the local model to finish its reply.",
	}
	if err := appendMessagesTx(ctx, s, tx, r.SessionID, msg); err != nil {
		return "", err
	}
	result.MessageID = msg.ID
	result.PortableReplacement.InvocationReceiptID = r.ReceiptID
	raw, err := json.Marshal(result)
	return string(raw), err
}
