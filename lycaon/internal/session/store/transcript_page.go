package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"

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

// GetTranscriptPage reads one transcript window with its watermark.
func (s *sqlTranscript) GetTranscriptPage(ctx context.Context, id string, q api.TranscriptPageQuery) (api.SessionTranscriptPage, error) {
	var page api.SessionTranscriptPage
	err := s.ReadTranscriptSnapshot(ctx, id, func(snapshot TranscriptSnapshot) (err error) {
		page, err = snapshot.Page(ctx, q)
		return err
	})
	return page, err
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

func reverseMessages(msgs []api.Message) {
	for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
		msgs[i], msgs[j] = msgs[j], msgs[i]
	}
}

// transcriptOrdBounds reports the ord span a transcript holds; an empty
// transcript (both bounds zero) has none.
func transcriptOrdBounds(minOrd, maxOrd int64) *api.TranscriptOrdBounds {
	if minOrd <= 0 || maxOrd <= 0 {
		return nil
	}
	return &api.TranscriptOrdBounds{FirstOrd: minOrd, LastOrd: maxOrd}
}

func loadWorkerTranscriptPage(
	ctx context.Context,
	queries *db.Queries,
	sessionID string,
	query api.TranscriptPageQuery,
) ([]api.Message, db.GetWorkerJobMessageOrdBoundsRow, error) {
	workerJobID := db.NullString(strings.TrimSpace(query.WorkerID))
	limit := int64(query.EffectiveLimit())
	var rows []db.ListSessionMessagesRow
	switch {
	case query.Before != nil:
		found, err := queries.ListWorkerJobMessagesBeforeOrd(ctx, db.ListWorkerJobMessagesBeforeOrdParams{
			SessionID: sessionID, WorkerJobID: workerJobID, Ord: *query.Before, Limit: limit,
		})
		if err != nil {
			return nil, db.GetWorkerJobMessageOrdBoundsRow{}, err
		}
		rows = make([]db.ListSessionMessagesRow, len(found))
		for i, row := range found {
			rows[i] = db.ListSessionMessagesRow(row)
		}
	case query.After != nil:
		found, err := queries.ListWorkerJobMessagesAfterOrd(ctx, db.ListWorkerJobMessagesAfterOrdParams{
			SessionID: sessionID, WorkerJobID: workerJobID, Ord: *query.After, Limit: limit,
		})
		if err != nil {
			return nil, db.GetWorkerJobMessageOrdBoundsRow{}, err
		}
		rows = make([]db.ListSessionMessagesRow, len(found))
		for i, row := range found {
			rows[i] = db.ListSessionMessagesRow(row)
		}
	default:
		found, err := queries.ListWorkerJobMessagesTail(ctx, db.ListWorkerJobMessagesTailParams{
			SessionID: sessionID, WorkerJobID: workerJobID, Limit: limit,
		})
		if err != nil {
			return nil, db.GetWorkerJobMessageOrdBoundsRow{}, err
		}
		rows = make([]db.ListSessionMessagesRow, len(found))
		for i, row := range found {
			rows[i] = db.ListSessionMessagesRow(row)
		}
	}
	messages := make([]api.Message, 0, len(rows))
	for _, row := range rows {
		message, err := messageFromRow(row)
		if err != nil {
			return nil, db.GetWorkerJobMessageOrdBoundsRow{}, err
		}
		messages = append(messages, message)
	}
	if query.After == nil {
		reverseMessages(messages)
	}
	bounds, err := queries.GetWorkerJobMessageOrdBounds(ctx, db.GetWorkerJobMessageOrdBoundsParams{
		SessionID: sessionID, WorkerJobID: workerJobID,
	})
	if err != nil {
		return nil, db.GetWorkerJobMessageOrdBoundsRow{}, err
	}
	return messages, bounds, nil
}

func workerWindowHasMore(minOrd, maxOrd int64, window []api.Message, query api.TranscriptPageQuery) (before, after bool) {
	if minOrd == 0 || maxOrd == 0 {
		return false, false
	}
	if len(window) > 0 {
		return minOrd < window[0].Ord, maxOrd > window[len(window)-1].Ord
	}
	switch {
	case query.Before != nil:
		return minOrd < *query.Before, maxOrd >= *query.Before
	case query.After != nil:
		return minOrd <= *query.After, maxOrd > *query.After
	default:
		return false, false
	}
}

func sqlExists(v int64) bool { return v != 0 }

func sqlWindowHasMore(ctx context.Context, q *db.Queries, sessionID string, window []api.Message, query api.TranscriptPageQuery) (before, after bool, err error) {
	if len(window) > 0 {
		oldest, newest := window[0].Ord, window[len(window)-1].Ord
		n, err := q.SessionHasMessageBeforeOrd(ctx, db.SessionHasMessageBeforeOrdParams{
			SessionID: sessionID,
			Ord:       oldest,
		})
		if err != nil {
			return false, false, err
		}
		m, err := q.SessionHasMessageAfterOrd(ctx, db.SessionHasMessageAfterOrdParams{
			SessionID: sessionID,
			Ord:       newest,
		})
		return sqlExists(n), sqlExists(m), err
	}
	switch {
	case query.Before != nil:
		n, err := q.SessionHasMessageBeforeOrd(ctx, db.SessionHasMessageBeforeOrdParams{
			SessionID: sessionID,
			Ord:       *query.Before,
		})
		if err != nil {
			return false, false, err
		}
		m, err := q.SessionHasMessageAtOrAfterOrd(ctx, db.SessionHasMessageAtOrAfterOrdParams{
			SessionID: sessionID,
			Ord:       *query.Before,
		})
		return sqlExists(n), sqlExists(m), err
	case query.After != nil:
		m, err := q.SessionHasMessageAfterOrd(ctx, db.SessionHasMessageAfterOrdParams{
			SessionID: sessionID,
			Ord:       *query.After,
		})
		if err != nil {
			return false, false, err
		}
		n, err := q.SessionHasMessageAtOrBeforeOrd(ctx, db.SessionHasMessageAtOrBeforeOrdParams{
			SessionID: sessionID,
			Ord:       *query.After,
		})
		return sqlExists(n), sqlExists(m), err
	default:
		return false, false, nil
	}
}

// LatestWorkerSummary reads the newest durable WorkerSummary and paired
// SourceContext for one worker job in sessionID using the bounded generated
// GetLatestWorkerSummaryMessage query (ORDER BY ord DESC, seq DESC, id DESC
// LIMIT 1) and messageFromRow codec (which decodes SourceContext from
// navigation_refs_json via sourceref).
func LatestWorkerSummary(ctx context.Context, database db.DBTX, sessionID, jobID string) (messageview.WorkerSummaryProjection, bool, error) {
	if err := ctx.Err(); err != nil {
		return messageview.WorkerSummaryProjection{}, false, err
	}
	if database == nil {
		return messageview.WorkerSummaryProjection{}, false, nil
	}
	sessionID = strings.TrimSpace(sessionID)
	jobID = strings.TrimSpace(jobID)
	if sessionID == "" || jobID == "" {
		return messageview.WorkerSummaryProjection{}, false, nil
	}
	row, err := db.New(database).GetLatestWorkerSummaryMessage(ctx, db.GetLatestWorkerSummaryMessageParams{
		SessionID:   sessionID,
		WorkerJobID: db.NullString(jobID),
	})
	if errors.Is(err, sql.ErrNoRows) {
		return messageview.WorkerSummaryProjection{}, false, nil
	}
	if err != nil {
		return messageview.WorkerSummaryProjection{}, false, err
	}
	msg, err := messageFromRow(db.ListSessionMessagesRow(row))
	if err != nil {
		return messageview.WorkerSummaryProjection{}, false, err
	}
	if msg.WorkerSummary == nil {
		return messageview.WorkerSummaryProjection{}, false, nil
	}
	srcCtx := msg.SourceContext
	if srcCtx == nil {
		srcCtx = msg.WorkerSummary.SourceContext
	}
	return messageview.WorkerSummaryProjection{
		Summary:       msg.WorkerSummary,
		SourceContext: srcCtx,
		Ord:           msg.Ord,
	}, true, nil
}

// LatestWorkerSummaries returns the newest durable WorkerSummary and paired
// SourceContext for each requested worker job ID in sessionID.
func (s *sqlTranscript) LatestWorkerSummaries(ctx context.Context, sessionID string, jobIDs []string) (map[string]messageview.WorkerSummaryProjection, error) {
	return latestWorkerSummaries(ctx, s.core.db, sessionID, jobIDs)
}

func latestWorkerSummaries(ctx context.Context, database db.DBTX, sessionID string, jobIDs []string) (map[string]messageview.WorkerSummaryProjection, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(jobIDs) == 0 {
		return nil, nil
	}
	var out map[string]messageview.WorkerSummaryProjection
	for _, rawID := range jobIDs {
		jobID := strings.TrimSpace(rawID)
		if jobID == "" {
			continue
		}
		proj, ok, err := LatestWorkerSummary(ctx, database, sessionID, jobID)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		if out == nil {
			out = make(map[string]messageview.WorkerSummaryProjection, len(jobIDs))
		}
		out[jobID] = proj
	}
	return out, nil
}
