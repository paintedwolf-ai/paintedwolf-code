package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/timelayout"
)

// BeginTurn creates a turn or adds an attempt to a recoverable turn.
func (t *sqlTurns) BeginTurn(ctx context.Context, in TurnStart) (TurnExecution, error) {
	if t == nil {
		return TurnExecution{}, fmt.Errorf("turn store unavailable")
	}
	return beginTurnSQL(ctx, t.core, in)
}

func beginTurnSQL(ctx context.Context, s *sqlCore, in TurnStart) (TurnExecution, error) {
	if s == nil || s.db == nil {
		return TurnExecution{}, fmt.Errorf("turn store unavailable")
	}
	in.ID = strings.TrimSpace(in.ID)
	if in.ID == "" {
		in.ID = uuid.NewString()
	}
	in.SessionID = strings.TrimSpace(in.SessionID)
	in.ProjectID = strings.TrimSpace(in.ProjectID)
	if in.SessionID == "" || in.ProjectID == "" || !validTurnOrigin(in.Origin) {
		return TurnExecution{}, fmt.Errorf("turn session, project, and origin are required")
	}
	protected, err := s.protectJournal(ctx, "turn", in.ID, in.ProjectID, in.SessionID, in.InputJSON)
	if err != nil {
		return TurnExecution{}, err
	}
	unlock, err := lockModeAdmission(ctx, s, in.SessionID)
	if err != nil {
		return TurnExecution{}, err
	}
	defer unlock()
	now := time.Now().UTC()
	attemptID := uuid.NewString()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return TurnExecution{}, fmt.Errorf("begin turn: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := admitModeSQL(ctx, s, tx, in.SessionID, nil, nil); err != nil {
		return TurnExecution{}, err
	}
	q := s.queries.WithTx(tx)
	if workerJobID := strings.TrimSpace(in.WorkerJobID); workerJobID != "" {
		recoveredID, recoverErr := q.FindRecoverableTurnByWorkerJob(ctx, db.FindRecoverableTurnByWorkerJobParams{
			WorkerJobID: workerJobID,
			Origin:      string(in.Origin),
		})
		switch {
		case recoverErr == nil:
			return resumeTurnTx(ctx, s, tx, recoveredID, in, attemptID, now)
		case !db.IsNoRows(recoverErr):
			return TurnExecution{}, recoverErr
		}
	}
	if len(in.SubmissionIDs) > 0 {
		submissionID := strings.TrimSpace(in.SubmissionIDs[0])
		if submissionID != "" {
			recoveredID, recoverErr := q.FindRecoveringTurnBySubmission(ctx, submissionID)
			switch {
			case recoverErr == nil:
				return resumeTurnTx(ctx, s, tx, recoveredID, in, attemptID, now)
			case !db.IsNoRows(recoverErr):
				return TurnExecution{}, recoverErr
			}
		}
	}
	if err := q.InsertTurn(ctx, db.InsertTurnParams{
		ID: in.ID, SessionID: in.SessionID, ProjectID: in.ProjectID,
		Origin: string(in.Origin), InputJson: protected,
		ActiveAttemptID: db.NullString(attemptID), CreatedAt: timelayout.Format(now), UpdatedAt: timelayout.Format(now),
		ProgressedAt: timelayout.Format(now),
	}); err != nil {
		return TurnExecution{}, fmt.Errorf("insert turn: %w", err)
	}
	if err := q.InsertTurnAttempt(ctx, db.InsertTurnAttemptParams{
		ID: attemptID, TurnID: in.ID, Attempt: 1,
		StartedAt: timelayout.Format(now), UpdatedAt: timelayout.Format(now),
	}); err != nil {
		return TurnExecution{}, fmt.Errorf("insert turn attempt: %w", err)
	}
	for position, submissionID := range in.SubmissionIDs {
		submissionID = strings.TrimSpace(submissionID)
		if submissionID == "" {
			continue
		}
		if err := q.LinkTurnSubmission(ctx, db.LinkTurnSubmissionParams{
			TurnID: in.ID, SubmissionID: submissionID, Position: int64(position),
		}); err != nil {
			return TurnExecution{}, fmt.Errorf("link turn submission: %w", err)
		}
	}
	if workerJobID := strings.TrimSpace(in.WorkerJobID); workerJobID != "" {
		if err := q.LinkWorkerTurn(ctx, db.LinkWorkerTurnParams{WorkerJobID: workerJobID, TurnID: in.ID}); err != nil {
			return TurnExecution{}, fmt.Errorf("link worker turn: %w", err)
		}
	}
	if in.Origin == TurnOriginUser {
		if err := q.ClearSessionCloseoutHead(ctx, in.SessionID); err != nil {
			return TurnExecution{}, err
		}
	}
	if err := q.SetSessionTurnHead(ctx, db.SetSessionTurnHeadParams{SessionID: in.SessionID, TurnID: in.ID}); err != nil {
		return TurnExecution{}, err
	}
	if err := tx.Commit(); err != nil {
		return TurnExecution{}, fmt.Errorf("commit turn: %w", err)
	}
	s.outbox.Notify()
	return TurnExecution{
		Turn: Turn{
			ID: in.ID, SessionID: in.SessionID, ProjectID: in.ProjectID,
			Origin: in.Origin, InputJSON: in.InputJSON, Status: TurnStatusRunning,
			Revision: 1, ActiveAttemptID: attemptID, CreatedAt: now, UpdatedAt: now, ProgressedAt: now,
		},
		Attempt: TurnAttempt{
			ID: attemptID, TurnID: in.ID, Attempt: 1, Status: TurnStatusRunning,
			Phase: TurnPhasePreparing, CheckpointJSON: "{}", StartedAt: now, UpdatedAt: now,
		},
	}, nil
}

func resumeTurnTx(
	ctx context.Context,
	s *sqlCore,
	tx *sql.Tx,
	turnID string,
	in TurnStart,
	attemptID string,
	now time.Time,
) (TurnExecution, error) {
	q := s.queries.WithTx(tx)
	turnRow, err := q.GetTurn(ctx, turnID)
	if err != nil {
		return TurnExecution{}, err
	}
	turn, err := s.turnFromDB(ctx, turnRow)
	if err != nil {
		return TurnExecution{}, err
	}
	if turn.SessionID != in.SessionID || turn.ProjectID != in.ProjectID {
		return TurnExecution{}, fmt.Errorf("recovering turn identity mismatch: %s", turnID)
	}
	nextAttempt, err := q.NextTurnAttempt(ctx, turnID)
	if err != nil {
		return TurnExecution{}, err
	}
	if err := q.InsertTurnAttempt(ctx, db.InsertTurnAttemptParams{
		ID: attemptID, TurnID: turnID, Attempt: nextAttempt,
		StartedAt: timelayout.Format(now), UpdatedAt: timelayout.Format(now),
	}); err != nil {
		return TurnExecution{}, err
	}
	rows, err := q.ResumeTurn(ctx, db.ResumeTurnParams{
		ActiveAttemptID: db.NullString(attemptID), UpdatedAt: timelayout.Format(now), ID: turnID,
	})
	if err != nil {
		return TurnExecution{}, err
	}
	if rows != 1 {
		return TurnExecution{}, fmt.Errorf("turn resume claim lost: %s", turnID)
	}
	turn.Status = TurnStatusRunning
	turn.Revision++
	turn.ActiveAttemptID = attemptID
	turn.Error = ""
	turn.UpdatedAt = now
	turn.CompletedAt = nil
	attempt := TurnAttempt{
		ID: attemptID, TurnID: turnID, Attempt: int(nextAttempt), Status: TurnStatusRunning,
		Phase: TurnPhasePreparing, CheckpointJSON: "{}", StartedAt: now, UpdatedAt: now,
	}
	if err := q.SetSessionTurnHead(ctx, db.SetSessionTurnHeadParams{SessionID: in.SessionID, TurnID: turnID}); err != nil {
		return TurnExecution{}, err
	}
	if err := tx.Commit(); err != nil {
		return TurnExecution{}, err
	}
	s.outbox.Notify()
	return TurnExecution{Turn: turn, Attempt: attempt}, nil
}

// CheckpointTurn advances one active attempt at a restart-safe boundary.
// TouchTurnProgress records durable progress of a running turn: a model
// response or a tool result was accounted.
func (t *sqlTurns) TouchTurnProgress(ctx context.Context, turnID string) error {
	_, err := t.core.queries.TouchTurnProgress(ctx, db.TouchTurnProgressParams{ProgressedAt: timelayout.Format(time.Now().UTC()), ID: turnID})
	return err
}

func (t *sqlTurns) CheckpointTurn(ctx context.Context, turnID, attemptID string, phase TurnPhase, checkpointJSON string) error {
	s := t.core
	if !validTurnPhase(phase) || phase == TurnPhaseComplete {
		return fmt.Errorf("invalid active turn phase %q", phase)
	}
	if strings.TrimSpace(checkpointJSON) == "" {
		checkpointJSON = "{}"
	}
	now := timelayout.Format(time.Now().UTC())
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	if err := checkpointTurnTx(ctx, q, turnID, attemptID, phase, checkpointJSON, now); err != nil {
		return err
	}
	return tx.Commit()
}

// SettleModelOutput copies one live output into immutable storage exactly once.
func (t *sqlTurns) SettleModelOutput(ctx context.Context, out ModelOutput) (ModelOutput, error) {
	return publishModelOutput(ctx, out, func(ctx context.Context, out ModelOutput) (ModelOutput, error) {
		return settleModelOutputSQL(ctx, t.core, out)
	})
}

func settleModelOutputSQL(ctx context.Context, s *sqlCore, out ModelOutput) (ModelOutput, error) {
	if out.ID == "" || out.TurnAttemptID == "" || out.SessionID == "" || out.MessageID == "" || out.Iteration <= 0 {
		return ModelOutput{}, fmt.Errorf("model output identity required")
	}
	now := time.Now().UTC()
	if out.CreatedAt.IsZero() {
		out.CreatedAt = now
	}
	if out.SettledAt.IsZero() {
		out.SettledAt = now
	}
	release := bloblifecycle.AcquirePublication(s.dataDir)
	defer release()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ModelOutput{}, err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	if _, err := q.GetModelOutput(ctx, out.ID); db.IsNoRows(err) {
		active, err := q.SessionHasActiveTurnAttempt(ctx, db.SessionHasActiveTurnAttemptParams{
			SessionID: out.SessionID, AttemptID: db.NullString(out.TurnAttemptID),
		})
		if err != nil {
			return ModelOutput{}, err
		}
		if active == 0 {
			return ModelOutput{}, fmt.Errorf("model output attempt claim lost")
		}
	} else if err != nil {
		return ModelOutput{}, err
	}
	projectID, err := q.GetSessionProjectID(ctx, out.SessionID)
	if err != nil {
		return ModelOutput{}, fmt.Errorf("resolve model output project: %w", err)
	}
	sha, err := writeModelOutputBlob(ctx, s, q, projectID, out.Content, out.ToolCallsJSON, out.ReasoningJSON)
	if err != nil {
		return ModelOutput{}, err
	}
	if err := insertSettledModelOutput(ctx, q, out, projectID, sha); err != nil {
		return ModelOutput{}, err
	}
	committedRow, err := q.GetModelOutput(ctx, out.ID)
	if err != nil {
		return ModelOutput{}, err
	}
	if !sameSettledModelOutputRow(committedRow, out, sha) {
		return ModelOutput{}, fmt.Errorf("model output id %s reused with different content or identity", out.ID)
	}
	committed := out
	committed.CreatedAt, err = db.ParseTime(committedRow.CreatedAt)
	if err != nil {
		return ModelOutput{}, err
	}
	committed.SettledAt, err = db.ParseTime(committedRow.SettledAt)
	if err != nil {
		return ModelOutput{}, err
	}
	if reqID := strings.TrimSpace(out.RequestID); reqID != "" {
		if err := RecordResponseProvenanceTx(ctx, q, out.SessionID, reqID, out.MessageID); err != nil {
			return ModelOutput{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return ModelOutput{}, err
	}
	return committed, nil
}

func insertSettledModelOutput(ctx context.Context, q *db.Queries, out ModelOutput, projectID, sha string) error {
	err := q.InsertModelOutput(ctx, db.InsertModelOutputParams{
		ID: out.ID, TurnAttemptID: out.TurnAttemptID, SessionID: out.SessionID, ProjectID: projectID,
		Iteration: int64(out.Iteration), MessageID: out.MessageID, ProviderID: out.ProviderID,
		Model: out.Model, ContentBlobSha256: sha, FinishReason: out.FinishReason, Scripted: boolInt(out.Scripted),
		CreatedAt: timelayout.Format(out.CreatedAt), SettledAt: timelayout.Format(out.SettledAt),
	})
	if err != nil && db.IsUniqueConstraint(err) {
		return &ModelOutputIterationCollisionError{TurnAttemptID: out.TurnAttemptID, Iteration: out.Iteration}
	}
	return err
}

// SettledModelOutputIteration returns the last settled iteration for an attempt.
func (t *sqlTurns) SettledModelOutputIteration(ctx context.Context, attemptID string) (int, error) {
	if strings.TrimSpace(attemptID) == "" {
		return 0, nil
	}
	iteration, err := t.core.queries.MaxSettledModelOutputIteration(ctx, attemptID)
	return int(iteration), err
}

const (
	responseProvenanceReqPrefix  = "model_response_provenance:req:"
	responseProvenanceRespPrefix = "model_response_provenance:resp:"
)

// ErrResponseProvenanceConflict reports an attempt to reassign an already
// committed dispatched-request-to-response association in either direction.
var ErrResponseProvenanceConflict = errors.New("dispatched request and response provenance conflict")

func responseProvenanceReqSessionPrefix(sessionID string) string {
	sid := strings.TrimSpace(sessionID)
	return fmt.Sprintf("%s%d:%s:", responseProvenanceReqPrefix, len(sid), sid)
}

func responseProvenanceRespSessionPrefix(sessionID string) string {
	sid := strings.TrimSpace(sessionID)
	return fmt.Sprintf("%s%d:%s:", responseProvenanceRespPrefix, len(sid), sid)
}

func responseProvenanceReqKey(sessionID, requestID string) string {
	return responseProvenanceReqSessionPrefix(sessionID) + strings.TrimSpace(requestID)
}

func responseProvenanceRespKey(sessionID, responseID string) string {
	return responseProvenanceRespSessionPrefix(sessionID) + strings.TrimSpace(responseID)
}

// RecordResponseProvenanceTx immutably associates (sessionID, requestID) <-> responseID
// inside the caller's SQLite transaction. Identical replays succeed; conflicting
// reassignments in either direction fail with ErrResponseProvenanceConflict.
func RecordResponseProvenanceTx(ctx context.Context, q *db.Queries, sessionID, requestID, responseID string) error {
	sessionID = strings.TrimSpace(sessionID)
	requestID = strings.TrimSpace(requestID)
	responseID = strings.TrimSpace(responseID)
	if q == nil || sessionID == "" || requestID == "" || responseID == "" {
		return nil
	}
	reqKey := responseProvenanceReqKey(sessionID, requestID)
	respKey := responseProvenanceRespKey(sessionID, responseID)

	existingResp, err := q.GetStoreMetaValue(ctx, reqKey)
	if err != nil && !db.IsNoRows(err) {
		return err
	}
	if err == nil && strings.TrimSpace(existingResp) != responseID {
		return ErrResponseProvenanceConflict
	}

	existingReq, err := q.GetStoreMetaValue(ctx, respKey)
	if err != nil && !db.IsNoRows(err) {
		return err
	}
	if err == nil && strings.TrimSpace(existingReq) != requestID {
		return ErrResponseProvenanceConflict
	}

	if err := q.InsertStoreMetaIfAbsent(ctx, db.InsertStoreMetaIfAbsentParams{Key: reqKey, Value: responseID}); err != nil {
		return err
	}
	if err := q.InsertStoreMetaIfAbsent(ctx, db.InsertStoreMetaIfAbsentParams{Key: respKey, Value: requestID}); err != nil {
		return err
	}

	gotResp, err := q.GetStoreMetaValue(ctx, reqKey)
	if err != nil {
		return err
	}
	gotReq, err := q.GetStoreMetaValue(ctx, respKey)
	if err != nil {
		return err
	}
	if strings.TrimSpace(gotResp) != responseID || strings.TrimSpace(gotReq) != requestID {
		return ErrResponseProvenanceConflict
	}
	return nil
}

// RecordResponseProvenance commits an immutable 1-to-1 association between
// requestID and responseID in its own transaction when settlement does not run
// through SettleModelOutput.
func RecordResponseProvenance(ctx context.Context, sqlDB *db.Store, sessionID, requestID, responseID string) error {
	if sqlDB == nil {
		return nil
	}
	tx, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := RecordResponseProvenanceTx(ctx, db.New(sqlDB).WithTx(tx), sessionID, requestID, responseID); err != nil {
		return err
	}
	return tx.Commit()
}

// LookupCommittedResponseForRequest validates bidirectional provenance for
// (sessionID, requestID) and confirms that the referenced response is durably
// committed in messages or model_outputs.
func LookupCommittedResponseForRequest(ctx context.Context, sqlDB *db.Store, sessionID, requestID string) (string, error) {
	sessionID = strings.TrimSpace(sessionID)
	requestID = strings.TrimSpace(requestID)
	if sqlDB == nil || sessionID == "" || requestID == "" {
		return "", nil
	}
	q := db.New(sqlDB)
	responseID, err := q.GetStoreMetaValue(ctx, responseProvenanceReqKey(sessionID, requestID))
	if db.IsNoRows(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	responseID = strings.TrimSpace(responseID)
	if responseID == "" {
		return "", nil
	}
	backRequestID, err := q.GetStoreMetaValue(ctx, responseProvenanceRespKey(sessionID, responseID))
	if db.IsNoRows(err) {
		return "", ErrResponseProvenanceConflict
	}
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(backRequestID) != requestID {
		return "", ErrResponseProvenanceConflict
	}
	var exists int
	err = sqlDB.QueryRowContext(ctx,
		`SELECT 1 WHERE EXISTS (
			SELECT 1 FROM messages WHERE id = ? AND session_id = ? AND role = 'assistant'
		) OR EXISTS (
			SELECT 1 FROM model_outputs WHERE message_id = ? AND session_id = ?
		)`,
		responseID, sessionID, responseID, sessionID,
	).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if exists != 1 {
		return "", nil
	}
	return responseID, nil
}

// ForgetSessionResponseProvenance atomically deletes both forward and reverse
// persisted response provenance bindings owned by sessionID using exact,
// case-sensitive length-prefixed matching. Any failure rolls back both deletes.
func ForgetSessionResponseProvenance(ctx context.Context, sqlDB *db.Store, sessionID string) error {
	sessionID = strings.TrimSpace(sessionID)
	if sqlDB == nil || sessionID == "" {
		return nil
	}
	reqPrefix := responseProvenanceReqSessionPrefix(sessionID)
	respPrefix := responseProvenanceRespSessionPrefix(sessionID)
	tx, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM store_meta WHERE substr(key, 1, length(?)) = ?`, reqPrefix, reqPrefix); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM store_meta WHERE substr(key, 1, length(?)) = ?`, respPrefix, respPrefix); err != nil {
		return err
	}
	return tx.Commit()
}
