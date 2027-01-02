package store

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/timelayout"
)

// ListOperationPromptAttachmentRetentions returns one operation's claims.
func (a *sqlAttachmentBlobs) ListOperationPromptAttachmentRetentions(ctx context.Context, operationID string) ([]PromptAttachmentRetention, error) {
	rows, err := a.core.queries.ListOperationPromptAttachmentRetentions(ctx, operationID)
	if err != nil {
		return nil, fmt.Errorf("list operation prompt attachment retentions: %w", err)
	}
	out := make([]PromptAttachmentRetention, 0, len(rows))
	for _, row := range rows {
		out = append(out, PromptAttachmentRetention{
			ProjectID: row.ProjectID, OperationID: row.OperationID, BlobID: row.BlobID,
		})
	}
	return out, nil
}

// PromptAttachmentBlobRetained reports whether durable history claims a blob.
func (a *sqlAttachmentBlobs) PromptAttachmentBlobRetained(ctx context.Context, projectID, blobID string) (bool, error) {
	retained, err := a.core.queries.PromptAttachmentBlobRetained(ctx, db.PromptAttachmentBlobRetainedParams{
		TargetProjectID: strings.TrimSpace(projectID),
		TargetBlobID:    strings.TrimSpace(blobID),
	})
	if err != nil {
		return false, fmt.Errorf("check prompt attachment retention: %w", err)
	}
	return retained != 0, nil
}

// RecordPromptAttachmentBlob records one materialized body.
func (a *sqlAttachmentBlobs) RecordPromptAttachmentBlob(ctx context.Context, projectID, blobID string, byteSize int64) error {
	if byteSize < 0 {
		return fmt.Errorf("record prompt attachment blob: negative byte size")
	}
	err := a.core.queries.UpsertPromptAttachmentBlob(ctx, db.UpsertPromptAttachmentBlobParams{
		ProjectID: strings.TrimSpace(projectID),
		BlobID:    strings.TrimSpace(blobID),
		ByteSize:  byteSize,
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		return fmt.Errorf("record prompt attachment blob: %w", err)
	}
	return nil
}

// DeletePromptAttachmentBlob removes one materialized-body record.
func (a *sqlAttachmentBlobs) DeletePromptAttachmentBlob(ctx context.Context, projectID, blobID string) error {
	s := a.core
	projectID = strings.TrimSpace(projectID)
	blobID = strings.TrimSpace(blobID)
	rows, err := s.queries.DeletePromptAttachmentBlob(ctx, db.DeletePromptAttachmentBlobParams{
		ProjectID: projectID, BlobID: blobID,
	})
	if err != nil {
		return fmt.Errorf("delete prompt attachment blob: %w", err)
	}
	if rows == 0 {
		exists, existsErr := s.queries.PromptAttachmentBlobExists(ctx, db.PromptAttachmentBlobExistsParams{
			ProjectID: projectID, BlobID: blobID,
		})
		if existsErr != nil {
			return fmt.Errorf("inspect prompt attachment blob: %w", existsErr)
		}
		if exists != 0 {
			return ErrPromptAttachmentRetained
		}
	}
	return nil
}

// ListPromptAttachmentReclaimCandidates returns an aged bounded batch.
func (a *sqlAttachmentBlobs) ListPromptAttachmentReclaimCandidates(
	ctx context.Context, projectID string, createdBefore time.Time, limit int,
) ([]string, error) {
	if limit <= 0 {
		return nil, nil
	}
	rows, err := a.core.queries.ListPromptAttachmentReclaimCandidates(ctx, db.ListPromptAttachmentReclaimCandidatesParams{
		ProjectID:     strings.TrimSpace(projectID),
		CreatedBefore: createdBefore.UTC().Format(time.RFC3339Nano),
		BatchLimit:    int64(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("list prompt attachment reclaim candidates: %w", err)
	}
	return rows, nil
}

// PromptAttachmentStorageUsage reports recorded project bytes.
func (a *sqlAttachmentBlobs) PromptAttachmentStorageUsage(ctx context.Context, projectID string) (int64, error) {
	total, err := a.core.queries.SumProjectPromptAttachmentBytes(ctx, strings.TrimSpace(projectID))
	if err != nil {
		return 0, fmt.Errorf("sum prompt attachment bytes: %w", err)
	}
	return total, nil
}

func (sub *sqlSubmissions) InterruptPromptSubmissionsBySession(ctx context.Context, sessionID string) error {
	s := sub.core
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin prompt submission interruption: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	queries := s.queries.WithTx(tx)
	now := db.NullString(time.Now().UTC().Format(time.RFC3339Nano))
	if _, err := queries.CancelQueuedPromptSubmissionsBySession(ctx, db.CancelQueuedPromptSubmissionsBySessionParams{
		CompletedAt: now, SessionID: sessionID,
	}); err != nil {
		return fmt.Errorf("cancel queued prompt submissions for session: %w", err)
	}
	if err := interruptCanceledTurns(ctx, queries); err != nil {
		return err
	}
	if err := queries.ReleaseSessionQueue(ctx, sessionID); err != nil {
		return fmt.Errorf("release the queue of a stopped session: %w", err)
	}
	if _, err := queries.InterruptRunningPromptSubmissionsBySession(ctx, db.InterruptRunningPromptSubmissionsBySessionParams{
		CompletedAt: now, SessionID: sessionID,
	}); err != nil {
		return fmt.Errorf("interrupt running prompt submissions for session: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit prompt submission interruption: %w", err)
	}
	return nil
}

// InterruptRunningPromptSubmissionsBySession interrupts running prompt submissions.
func (sub *sqlSubmissions) InterruptRunningPromptSubmissionsBySession(ctx context.Context, sessionID string) error {
	s := sub.core
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin running prompt interruption: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	queries := s.queries.WithTx(tx)
	if _, err := queries.InterruptRunningPromptSubmissionsBySession(ctx, db.InterruptRunningPromptSubmissionsBySessionParams{
		CompletedAt: db.NullString(time.Now().UTC().Format(time.RFC3339Nano)), SessionID: sessionID,
	}); err != nil {
		return fmt.Errorf("interrupt running prompt submissions for session: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit running prompt interruption: %w", err)
	}
	return nil
}

// ReturnStoppedPromptSubmissions lets every claimed prompt wait again that a stop
// met before its turn was at work. It returns those that had opened nothing; the
// others wait to run an interrupted turn again. When one of the unopened prompts
// holds the queue, the same write stores that. A waiting host turn has no text of
// a person to keep, so it is canceled here and its turn ends.
func (sub *sqlSubmissions) ReturnStoppedPromptSubmissions(ctx context.Context, sessionID string, holds func(inputJSON string) bool) ([]string, error) {
	tx, err := sub.core.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin the return of stopped prompts: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	queries := sub.core.queries.WithTx(tx)
	if _, err := queries.CancelQueuedHostPromptSubmissionsBySession(ctx, db.CancelQueuedHostPromptSubmissionsBySessionParams{
		CompletedAt: db.NullString(timelayout.Format(time.Now().UTC())), SessionID: sessionID,
	}); err != nil {
		return nil, fmt.Errorf("cancel waiting host turns: %w", err)
	}
	if err := interruptCanceledTurns(ctx, queries); err != nil {
		return nil, err
	}
	pending, err := queries.ListPendingPromptOpenings(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("list what the stopped prompts opened: %w", err)
	}
	var unopened []string
	held := false
	for _, row := range pending {
		if row.Status != string(PromptSubmissionRunning) || row.Opening != "" && row.TurnStatus != string(TurnStatusRecovering) {
			continue
		}
		if err := queries.ReturnPromptSubmission(ctx, row.ID); err != nil {
			return nil, fmt.Errorf("return stopped prompt %s: %w", row.ID, err)
		}
		if row.Opening == "" {
			unopened = append(unopened, row.ID)
			if holds != nil && !held {
				opened, err := sub.core.openJournal(ctx, "submission", row.ID, row.ProjectID, sessionID, row.InputJson)
				if err != nil {
					return nil, fmt.Errorf("open stopped prompt %s: %w", row.ID, err)
				}
				held = holds(opened)
			}
		}
	}
	if held {
		if err := queries.HoldSessionQueue(ctx, sessionID); err != nil {
			return nil, fmt.Errorf("hold the queue of stopped prompts: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit the return of stopped prompts: %w", err)
	}
	return unopened, nil
}

// QueuedPrompt is a prompt or host turn that waited through a restart.
type QueuedPrompt struct{ ID, SessionID, ChatID string }

// QueueHold reports the stored pause and per-window arranging holders for the session's queue.
func (sub *sqlSubmissions) QueueHold(ctx context.Context, sessionID string) (QueueHoldState, error) {
	holders, err := sub.core.queries.ListSessionQueueHolders(ctx, sessionID)
	if err != nil {
		return QueueHoldState{}, fmt.Errorf("read whether the queue is held: %w", err)
	}
	var state QueueHoldState
	for _, holder := range holders {
		if holder == "" {
			state.Paused = true
		} else {
			state.ArrangingClients = append(state.ArrangingClients, holder)
		}
	}
	return state, nil
}

// SetQueueHold stores that the person holds the session's queue or lets it go.
func (sub *sqlSubmissions) SetQueueHold(ctx context.Context, sessionID string, hold bool) error {
	var err error
	if hold {
		err = sub.core.queries.HoldSessionQueue(ctx, sessionID)
	} else {
		err = sub.core.queries.ReleaseSessionQueue(ctx, sessionID)
	}
	if err != nil {
		return fmt.Errorf("store the hold of the queue: %w", err)
	}
	return nil
}

// SetQueueArranging stores or clears one window's arranging hold without touching
// any explicit pause or another window's hold.
func (sub *sqlSubmissions) SetQueueArranging(ctx context.Context, sessionID, clientID string, arranging bool) error {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return fmt.Errorf("store the arranging hold of the queue: client_id required")
	}
	var err error
	if arranging {
		err = sub.core.queries.SetSessionQueueArranging(ctx, db.SetSessionQueueArrangingParams{
			SessionID: sessionID,
			Holder:    clientID,
		})
	} else {
		err = sub.core.queries.ClearSessionQueueArranging(ctx, db.ClearSessionQueueArrangingParams{
			SessionID: sessionID,
			Holder:    clientID,
		})
	}
	if err != nil {
		return fmt.Errorf("store the arranging hold of the queue: %w", err)
	}
	return nil
}

// RecoverPromptSubmissions returns the person prompts and host turns that run
// again after a restart.
func (sub *sqlSubmissions) RecoverPromptSubmissions(ctx context.Context) ([]QueuedPrompt, error) {
	return recoverPromptSubmissionsSQL(ctx, sub.core)
}

func recoverPromptSubmissionsSQL(ctx context.Context, s *sqlCore) ([]QueuedPrompt, error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin prompt recovery: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	if err := interruptUnpublishedAttempts(ctx, q, "", now); err != nil {
		return nil, err
	}
	if err := q.InterruptLostTurnSubmissions(ctx, db.NullString(now)); err != nil {
		return nil, fmt.Errorf("interrupt prompts of lost turns: %w", err)
	}
	if err := q.InterruptRecoveringHostPromptSubmissions(ctx, db.NullString(now)); err != nil {
		return nil, fmt.Errorf("interrupt host prompts: %w", err)
	}
	if err := q.RequeueRecoveredPromptSubmissions(ctx); err != nil {
		return nil, fmt.Errorf("requeue recovered prompts: %w", err)
	}
	rows, err := q.ListRunnablePrompts(ctx)
	if err != nil {
		return nil, fmt.Errorf("list queued prompt submissions: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit prompt recovery: %w", err)
	}
	queued := make([]QueuedPrompt, len(rows))
	for i, row := range rows {
		queued[i] = QueuedPrompt{ID: row.ID, SessionID: row.SessionID, ChatID: row.RootSessionID}
	}
	return queued, nil
}
