package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
)

// PutPromptSubmission inserts or replays one admission receipt.
func (sub *sqlSubmissions) PutPromptSubmission(ctx context.Context, in PromptSubmission) (*PromptSubmission, bool, error) {
	if sub == nil {
		return nil, false, fmt.Errorf("prompt submission store unavailable")
	}
	return putPromptSubmissionSQL(ctx, sub.core, in)
}

func putPromptSubmissionSQL(ctx context.Context, s *sqlCore, in PromptSubmission) (*PromptSubmission, bool, error) {
	if s == nil || s.db == nil {
		return nil, false, fmt.Errorf("prompt submission store unavailable")
	}
	createdAt := in.CreatedAt.UTC()
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	if err := in.validateAuthorship(); err != nil {
		return nil, false, err
	}
	protected, err := s.protectJournal(ctx, "submission", in.ID, in.ProjectID, in.SessionID, in.InputJSON)
	if err != nil {
		return nil, false, err
	}
	unlock, err := lockModeAdmission(ctx, s, in.SessionID)
	if err != nil {
		return nil, false, err
	}
	defer unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, fmt.Errorf("begin prompt submission: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	qtx := s.queries.WithTx(tx)
	rows, err := qtx.InsertPromptSubmission(ctx, db.InsertPromptSubmissionParams{
		ID: in.ID, SessionID: in.SessionID, ProjectID: in.ProjectID,
		InputDigest: in.InputDigest, InputJson: protected, CreatedAt: createdAt.Format(time.RFC3339Nano),
		Origin: string(in.Origin), SubmittedBy: db.NullString(in.SubmittedBy),
	})
	if err != nil {
		return nil, false, fmt.Errorf("insert prompt submission: %w", err)
	}
	rowData, err := qtx.GetPromptSubmission(ctx, in.ID)
	if err != nil {
		return nil, false, err
	}
	row, err := s.promptSubmissionFromRow(ctx, rowData)
	if err != nil {
		return nil, false, err
	}
	if !row.replays(in) {
		return nil, false, &PromptSubmissionConflictError{ID: in.ID}
	}
	if rows == 1 {
		if err := fenceHomeStartOperation(ctx, qtx, in, createdAt); err != nil {
			return nil, false, err
		}
		if err := admitModeSQL(ctx, s, tx, in.SessionID, in.Mode, nil); err != nil {
			return nil, false, err
		}
		for _, blobID := range normalizedBlobIDs(in.AttachmentBlobIDs) {
			if err := qtx.InsertPromptAttachmentAdmission(ctx, db.InsertPromptAttachmentAdmissionParams{
				SubmissionID: in.ID, ProjectID: in.ProjectID, BlobID: blobID,
			}); err != nil {
				return nil, false, fmt.Errorf("retain prompt attachment: %w", err)
			}
		}
	}
	if rows == 1 && in.Admission != nil && in.Admission.BeforeCommit != nil {
		if err := in.Admission.BeforeCommit(ctx, tx); err != nil {
			return nil, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, false, fmt.Errorf("commit prompt submission: %w", err)
	}
	s.outbox.Notify()
	return row, rows == 1, nil
}

// GetPromptSubmission reads one admission receipt.
func (sub *sqlSubmissions) GetPromptSubmission(ctx context.Context, id string) (*PromptSubmission, error) {
	row, err := sub.core.queries.GetPromptSubmission(ctx, id)
	if db.IsNoRows(err) {
		return nil, ErrPromptSubmissionNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get prompt submission: %w", err)
	}
	return sub.core.promptSubmissionFromRow(ctx, row)
}

// TurnReceipts returns every receipt linked into the turn the given one opened,
// in the order they were asked. A receipt that opened no turn stands alone.
func (sub *sqlSubmissions) TurnReceipts(ctx context.Context, id string) ([]PromptSubmission, error) {
	ids, err := sub.core.queries.ListTurnReceipts(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("list the receipts of a turn: %w", err)
	}
	if len(ids) == 0 {
		ids = []string{id}
	}
	receipts := make([]PromptSubmission, 0, len(ids))
	for _, linked := range ids {
		row, err := sub.GetPromptSubmission(ctx, linked)
		if err != nil {
			return nil, err
		}
		receipts = append(receipts, *row)
	}
	return receipts, nil
}

// OpenedReceipts lists the waiting receipts an interrupted turn or a stored
// message opened with, in its order, the given one among them. A receipt that
// opened nothing yet has none.
func (sub *sqlSubmissions) OpenedReceipts(ctx context.Context, sessionID, submissionID string) ([]string, error) {
	pending, err := sub.core.queries.ListPendingPromptOpenings(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("list what the pending prompts opened: %w", err)
	}
	at := slices.IndexFunc(pending, func(row db.ListPendingPromptOpeningsRow) bool { return row.ID == submissionID })
	if at < 0 || pending[at].Opening == "" {
		return nil, nil
	}
	var receipts []string
	for _, row := range pending {
		if row.Opening == pending[at].Opening && row.Status == string(PromptSubmissionQueued) {
			receipts = append(receipts, row.ID)
		}
	}
	return receipts, nil
}

// ListQueuedUserPromptSubmissions lists the waiting prompts of people, in
// admission order, and no host turn.
func (sub *sqlSubmissions) ListQueuedUserPromptSubmissions(ctx context.Context, sessionID string) ([]PromptSubmission, error) {
	rows, err := sub.core.queries.ListQueuedUserPromptSubmissionsBySession(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("list queued user prompt submissions: %w", err)
	}
	out := make([]PromptSubmission, 0, len(rows))
	for _, row := range rows {
		converted, convertErr := sub.core.promptSubmissionFromValues(
			ctx,
			row.ID, row.SessionID, row.AdmissionSeq, row.ProjectID, row.InputDigest, row.InputJson, row.Status,
			row.ClaimToken, row.ResultJson, PromptSubmissionFailure{Message: row.Error, Code: row.ErrorCode},
			row.CreatedAt, row.StartedAt, row.CompletedAt, row.Origin, row.SubmittedBy,
		)
		if convertErr != nil {
			return nil, convertErr
		}
		out = append(out, *converted)
	}
	return out, nil
}

// ListRunnablePromptSubmissions lists what the queue runs next: the waiting
// prompts of people and host wakes, in admission order.
func (sub *sqlSubmissions) ListRunnablePromptSubmissions(ctx context.Context, sessionID string) ([]PromptSubmission, error) {
	rows, err := sub.core.queries.ListRunnablePromptSubmissionsBySession(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("list runnable prompt submissions: %w", err)
	}
	out := make([]PromptSubmission, 0, len(rows))
	for _, row := range rows {
		converted, convertErr := sub.core.promptSubmissionFromValues(
			ctx,
			row.ID, row.SessionID, row.AdmissionSeq, row.ProjectID, row.InputDigest, row.InputJson, row.Status,
			row.ClaimToken, row.ResultJson, PromptSubmissionFailure{Message: row.Error, Code: row.ErrorCode},
			row.CreatedAt, row.StartedAt, row.CompletedAt, row.Origin, row.SubmittedBy,
		)
		if convertErr != nil {
			return nil, convertErr
		}
		out = append(out, *converted)
	}
	return out, nil
}

// ListUnsettledUserPromptSubmissionIDs lists human prompts that are queued or
// running, in admission order.
func (sub *sqlSubmissions) ListUnsettledUserPromptSubmissionIDs(ctx context.Context, sessionID string) ([]string, error) {
	ids, err := sub.core.queries.ListUnsettledUserPromptSubmissionIDs(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("list unsettled user prompt submissions: %w", err)
	}
	return ids, nil
}

// ClaimPromptSubmission uses status and token fences.
func (sub *sqlSubmissions) ClaimPromptSubmission(ctx context.Context, id string) (*PromptSubmission, bool, error) {
	if sub == nil {
		return nil, false, fmt.Errorf("prompt submission store unavailable")
	}
	return claimPromptSubmissionSQL(ctx, sub.core, id)
}

func claimPromptSubmissionSQL(ctx context.Context, s *sqlCore, id string) (*PromptSubmission, bool, error) {
	if s == nil || s.db == nil || s.queries == nil {
		return nil, false, fmt.Errorf("prompt submission store unavailable")
	}
	claimToken := uuid.NewString()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, fmt.Errorf("begin prompt submission claim: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	queries := s.queries.WithTx(tx)
	rows, err := queries.ClaimPromptSubmission(ctx, db.ClaimPromptSubmissionParams{
		ClaimToken: db.NullString(claimToken), StartedAt: db.NullString(now), ID: id,
	})
	if err != nil {
		return nil, false, fmt.Errorf("claim prompt submission: %w", err)
	}
	rowData, err := queries.GetPromptSubmission(ctx, id)
	if err != nil {
		return nil, false, err
	}
	row, err := s.promptSubmissionFromRow(ctx, rowData)
	if err != nil {
		return nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, fmt.Errorf("commit prompt submission claim: %w", err)
	}
	return row, rows == 1, nil
}

// ClaimPromptSubmissions atomically claims one queue turn. Either every receipt moves to
// running with its own fencing token or none does.
func (sub *sqlSubmissions) ClaimPromptSubmissions(ctx context.Context, ids []string) ([]PromptSubmission, bool, error) {
	if sub == nil {
		return nil, false, fmt.Errorf("prompt submission store unavailable")
	}
	return claimPromptSubmissionsSQL(ctx, sub.core, ids)
}

func claimPromptSubmissionsSQL(ctx context.Context, s *sqlCore, ids []string) ([]PromptSubmission, bool, error) {
	if s == nil || s.db == nil || s.queries == nil {
		return nil, false, fmt.Errorf("prompt submission store unavailable")
	}
	if len(ids) == 0 {
		return []PromptSubmission{}, true, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, fmt.Errorf("begin prompt submission claims: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	claimed, all, err := claimPromptSubmissionsTx(ctx, s, tx, ids)
	if err != nil || !all {
		return nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, fmt.Errorf("commit prompt submission claims: %w", err)
	}
	return claimed, true, nil
}

func claimPromptSubmissionsTx(ctx context.Context, s *sqlCore, tx *sql.Tx, ids []string) ([]PromptSubmission, bool, error) {
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if id == "" {
			return nil, false, fmt.Errorf("claim prompt submissions: empty id")
		}
		if _, exists := seen[id]; exists {
			return nil, false, fmt.Errorf("claim prompt submissions: duplicate id %s", id)
		}
		seen[id] = struct{}{}
	}
	queries := s.queries.WithTx(tx)
	out := make([]PromptSubmission, 0, len(ids))
	for _, id := range ids {
		claimToken := uuid.NewString()
		now := time.Now().UTC().Format(time.RFC3339Nano)
		rows, claimErr := queries.ClaimPromptSubmission(ctx, db.ClaimPromptSubmissionParams{
			ClaimToken: db.NullString(claimToken), StartedAt: db.NullString(now), ID: id,
		})
		if claimErr != nil {
			return nil, false, fmt.Errorf("claim prompt submission %s: %w", id, claimErr)
		}
		if rows != 1 {
			return nil, false, nil
		}
		row, getErr := queries.GetPromptSubmission(ctx, id)
		if getErr != nil {
			return nil, false, fmt.Errorf("read claimed prompt submission %s: %w", id, getErr)
		}
		converted, convertErr := s.promptSubmissionFromRow(ctx, row)
		if convertErr != nil {
			return nil, false, convertErr
		}
		out = append(out, *converted)
	}
	return out, true, nil
}

// SettleSentPromptsTx completes the receipts of prompts whose message tx stores
// inside the running turn, which then owes another answer.
func (sub *sqlSubmissions) SettleSentPromptsTx(ctx context.Context, tx *sql.Tx, ids []string) error {
	claimed, all, err := claimPromptSubmissionsTx(ctx, sub.core, tx, ids)
	if err != nil {
		return err
	}
	if !all {
		return fmt.Errorf("the receipts of a sent prompt are no longer claimable")
	}
	for _, row := range claimed {
		if err := sub.core.queries.WithTx(tx).ReopenAnsweredTurn(ctx, db.ReopenAnsweredTurnParams{
			UpdatedAt: timelayout.Format(time.Now().UTC()), SessionID: row.SessionID,
		}); err != nil {
			return err
		}
		if err := finishPromptSubmission(ctx, sub.core.queries.WithTx(tx), row.ID, row.ClaimToken, PromptSubmissionComplete, "", PromptSubmissionFailure{}); err != nil {
			return err
		}
	}
	return nil
}

// FailRefusedPromptsTx fails every claimed receipt in ids inside tx so that
// retaining a refused prompt without an open turn settles all linked receipts
// atomically with the stored message.
func (sub *sqlSubmissions) FailRefusedPromptsTx(ctx context.Context, tx *sql.Tx, ids []string, failure PromptSubmissionFailure) error {
	q := sub.core.queries.WithTx(tx)
	for _, id := range ids {
		row, err := q.GetPromptSubmission(ctx, id)
		if err != nil {
			return fmt.Errorf("read refused prompt submission %s: %w", id, err)
		}
		if PromptSubmissionStatus(row.Status) == PromptSubmissionFailed {
			continue
		}
		if err := finishPromptSubmission(ctx, q, row.ID, row.ClaimToken, PromptSubmissionFailed, "", failure); err != nil {
			return err
		}
	}
	return nil
}

// FinishPromptSubmission closes a matching fenced claim.
func (sub *sqlSubmissions) FinishPromptSubmission(ctx context.Context, id, claimToken string, status PromptSubmissionStatus, resultJSON string, failure PromptSubmissionFailure) error {
	if status != PromptSubmissionComplete && status != PromptSubmissionFailed && status != PromptSubmissionInterrupted {
		return fmt.Errorf("invalid terminal prompt submission status %q", status)
	}
	return finishPromptSubmission(ctx, sub.core.queries, id, claimToken, status, resultJSON, failure)
}

func finishPromptSubmission(ctx context.Context, queries *db.Queries, id, claimToken string, status PromptSubmissionStatus, resultJSON string, failure PromptSubmissionFailure) error {
	rows, err := queries.FinishPromptSubmission(ctx, db.FinishPromptSubmissionParams{
		Status: string(status), ResultJson: db.NullString(resultJSON),
		Error: failure.Message, ErrorCode: failure.Code,
		CompletedAt: db.NullString(time.Now().UTC().Format(time.RFC3339Nano)),
		ID:          id, ClaimToken: db.NullString(claimToken),
	})
	if err != nil {
		return fmt.Errorf("finish prompt submission: %w", err)
	}
	if rows != 1 {
		return fmt.Errorf("%w: %s", ErrPromptSubmissionClaimLost, id)
	}
	return nil
}

// ApplyModeAndQueuedPromptSubmissionInputs applies an optional session mode
// command and queued receipt input updates in one SQLite transaction.
func (sub *sqlSubmissions) ApplyModeAndQueuedPromptSubmissionInputs(
	ctx context.Context,
	sessionID string,
	mode *api.SessionMode,
	updates []PromptSubmissionInputUpdate,
) (bool, error) {
	if mode == nil && len(updates) == 0 {
		return true, nil
	}
	return sub.updateQueuedInputs(ctx, sessionID, mode, false, updates)
}

func protectQueuedSubmissionUpdates(ctx context.Context, s *sqlCore, updates []PromptSubmissionInputUpdate) ([]string, bool, error) {
	protected := make([]string, len(updates))
	for i, update := range updates {
		row, err := s.queries.GetPromptSubmission(ctx, update.ID)
		if db.IsNoRows(err) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		protected[i], err = s.protectJournal(ctx, "submission", update.ID, row.ProjectID, row.SessionID, update.InputJSON)
		if err != nil {
			return nil, false, err
		}
	}
	return protected, true, nil
}

// UpdateQueuedPromptSubmissionInputs updates a receipt set atomically.
func (sub *sqlSubmissions) UpdateQueuedPromptSubmissionInputs(
	ctx context.Context,
	updates []PromptSubmissionInputUpdate,
) (bool, error) {
	return sub.updateQueuedInputs(ctx, "", nil, false, updates)
}

// ReleaseQueueForSend applies an optional session mode command, updates a queued
// receipt set, and releases the session's queue hold in one transaction, so a
// failed send leaves none of them changed.
func (sub *sqlSubmissions) ReleaseQueueForSend(
	ctx context.Context,
	sessionID string,
	mode *api.SessionMode,
	updates []PromptSubmissionInputUpdate,
) (bool, error) {
	return sub.updateQueuedInputs(ctx, sessionID, mode, true, updates)
}

func (sub *sqlSubmissions) updateQueuedInputs(
	ctx context.Context,
	sessionID string,
	mode *api.SessionMode,
	releaseHold bool,
	updates []PromptSubmissionInputUpdate,
) (bool, error) {
	s := sub.core
	id := strings.TrimSpace(sessionID)
	protected, ok, err := protectQueuedSubmissionUpdates(ctx, s, updates)
	if err != nil || !ok {
		return ok, err
	}
	if mode != nil {
		unlock, err := lockModeAdmission(ctx, s, id)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				_, lookupErr := s.queries.GetSessionProjectID(ctx, id)
				if db.IsNoRows(lookupErr) {
					return false, ErrSessionNotFound
				}
			}
			return false, err
		}
		defer unlock()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin queued prompt input update: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if mode != nil {
		if err := applyModeIntent(ctx, sqlModeRecords{core: s, tx: tx}, id, mode, false, nil); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				_, lookupErr := s.queries.WithTx(tx).GetSessionProjectID(ctx, id)
				if db.IsNoRows(lookupErr) {
					return false, ErrSessionNotFound
				}
			}
			return false, err
		}
	}
	queries := s.queries.WithTx(tx)
	for i, update := range updates {
		rows, updateErr := queries.UpdateQueuedPromptSubmissionInput(ctx, db.UpdateQueuedPromptSubmissionInputParams{
			InputJson: protected[i],
			ID:        update.ID,
		})
		if updateErr != nil {
			return false, fmt.Errorf("update queued prompt submission %s: %w", update.ID, updateErr)
		}
		if rows != 1 {
			return false, nil
		}
	}
	if releaseHold {
		if err := queries.ReleaseSessionQueue(ctx, id); err != nil {
			return false, fmt.Errorf("release the queue for send: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit queued prompt input update: %w", err)
	}
	if mode != nil {
		s.outbox.Notify()
	}
	return true, nil
}

// CancelQueuedPromptSubmissions resolves one queue edit atomically.
func (sub *sqlSubmissions) CancelQueuedPromptSubmissions(ctx context.Context, ids []string) error {
	_, err := sub.cancelQueuedSubmissions(ctx, "", ids)
	return err
}

// CancelQueuedPromptSubmissionsInSession cancels queued receipts and, if no
// queued user prompts remain for sessionID in the same transaction, releases
// the session's queue hold. It returns whether the hold was released.
func (sub *sqlSubmissions) CancelQueuedPromptSubmissionsInSession(ctx context.Context, sessionID string, ids []string) (bool, error) {
	return sub.cancelQueuedSubmissions(ctx, sessionID, ids)
}

func (sub *sqlSubmissions) cancelQueuedSubmissions(ctx context.Context, sessionID string, ids []string) (bool, error) {
	s := sub.core
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin queued prompt cancellation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	queries := s.queries.WithTx(tx)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, id := range ids {
		if _, err := queries.CancelQueuedPromptSubmission(ctx, db.CancelQueuedPromptSubmissionParams{
			CompletedAt: db.NullString(now),
			ID:          id,
		}); err != nil {
			return false, fmt.Errorf("cancel queued prompt submission %s: %w", id, err)
		}
	}
	if err := interruptCanceledTurns(ctx, queries); err != nil {
		return false, err
	}
	released := false
	if sessionID != "" {
		remaining, err := queries.ListQueuedUserPromptSubmissionsBySession(ctx, sessionID)
		if err != nil {
			return false, fmt.Errorf("check remaining queued prompts for session: %w", err)
		}
		if len(remaining) == 0 {
			if err := queries.ReleaseSessionQueue(ctx, sessionID); err != nil {
				return false, fmt.Errorf("release the queue after removing the last prompt: %w", err)
			}
			released = true
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit queued prompt cancellations: %w", err)
	}
	return released, nil
}

// interruptCanceledTurns ends the interrupted turns whose prompts were canceled
// in the same transaction, so none of them reads as work still to come.
func interruptCanceledTurns(ctx context.Context, queries *db.Queries) error {
	if err := queries.InterruptTurnsOfCanceledSubmissions(ctx, timelayout.Format(time.Now().UTC())); err != nil {
		return fmt.Errorf("end the turns of canceled prompts: %w", err)
	}
	return nil
}
