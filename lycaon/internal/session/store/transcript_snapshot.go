package store

import (
	"context"
	"database/sql"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/pkg/api"
)

// TranscriptSnapshot reads one chat's transcript as it stood at one moment.
// Every read shares one transaction, so an append or a rewind between two pages
// cannot show in either.
type TranscriptSnapshot struct {
	tx        *sql.Tx
	queries   *db.Queries
	sessionID string
}

// ReadTranscriptSnapshot runs read over a consistent view of one transcript.
func (s *sqlTranscript) ReadTranscriptSnapshot(ctx context.Context, id string, read func(TranscriptSnapshot) error) error {
	tx, err := s.core.db.BeginReadTx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	queries := s.core.queries.WithTx(tx)
	if _, err := queries.GetSessionTranscriptSeq(ctx, id); err != nil {
		if db.IsNoRows(err) {
			return ErrSessionNotFound
		}
		return err
	}
	if err := read(TranscriptSnapshot{tx: tx, queries: queries, sessionID: id}); err != nil {
		return err
	}
	return tx.Commit()
}

// Page reads one transcript window.
func (s TranscriptSnapshot) Page(ctx context.Context, q api.TranscriptPageQuery) (api.SessionTranscriptPage, error) {
	return readTranscriptPage(ctx, s.queries, s.sessionID, q)
}

// MessageOrigins returns the stored origin of each message ID.
func (s TranscriptSnapshot) MessageOrigins(ctx context.Context, ids []string) (map[string]api.MessageOrigin, error) {
	return messageOrigins(ctx, s.queries, s.sessionID, ids)
}

// LatestWorkerSummaries returns the newest summary of each worker.
func (s TranscriptSnapshot) LatestWorkerSummaries(ctx context.Context, jobIDs []string) (map[string]messageview.WorkerSummaryProjection, error) {
	return latestWorkerSummaries(ctx, s.tx, s.sessionID, jobIDs)
}

// TurnLoadReceipts returns the receipts of the turns the given messages opened.
func (s TranscriptSnapshot) TurnLoadReceipts(ctx context.Context, openingMessageIDs []string) ([]TurnLoadReceipt, error) {
	return turnLoadReceiptsForTurns(ctx, s.queries, openingMessageIDs)
}
