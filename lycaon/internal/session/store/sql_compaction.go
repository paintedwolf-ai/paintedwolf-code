package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lycaon/lycaon/internal/timelayout"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/pkg/api"
)

type compactionProjection struct {
	Format       int                       `json:"format"`
	Messages     []api.Message             `json:"messages"`
	Continuation *messageview.Continuation `json:"continuation,omitempty"`
}

// PutCompactionView atomically publishes a fresh view and its next generation.
func (s *sqlCompaction) PutCompactionView(ctx context.Context, sessionID string, view CompactionView) error {
	if len(view.Messages) > messageview.MaxCompactionRows {
		return fmt.Errorf("compaction projection exceeds its row budget")
	}
	viewJSON, err := json.Marshal(compactionProjection{Format: 1, Messages: view.Messages, Continuation: view.Continuation})
	if err != nil {
		return err
	}
	core := s.core
	var oldRefs []messageSpillRef
	previousGeneration := 0
	err = updateSession(ctx, core, sessionID, func(sess *api.Session) {
		previousGeneration = sess.CompactionGeneration
		sess.CompactionGeneration = view.Generation
	}, nil, func(tx *sql.Tx) error {
		if view.Generation != previousGeneration+1 {
			return fmt.Errorf("compaction generation changed")
		}
		qtx := core.queries.WithTx(tx)
		if err := validateCompactionSource(ctx, qtx, sessionID, view); err != nil {
			return err
		}
		projectID, err := qtx.GetSessionProjectID(ctx, sessionID)
		if err != nil {
			return err
		}
		oldRows, err := qtx.ListSessionCompactionSpillRefs(ctx, sessionID)
		if err != nil {
			return err
		}
		oldRefs = spillRefsFromCompactionRows(oldRows)
		if err := qtx.UpsertCompactionView(ctx, db.UpsertCompactionViewParams{
			SessionID:               sessionID,
			Generation:              int64(view.Generation),
			ViewJson:                string(viewJSON),
			CoveredThroughOrd:       view.CoveredThroughOrd,
			CoveredThroughMessageID: db.NullString(view.CoveredThroughID),
			SourceSeq:               view.SourceSeq,
			TokensBefore:            int64(view.TokensBefore),
			TokensAfter:             int64(view.TokensAfter),
			CreatedAt:               timelayout.Format(time.Now().UTC()),
		}); err != nil {
			return err
		}
		if err := qtx.DeleteCompactionSpillRefs(ctx, sessionID); err != nil {
			return err
		}
		if err := writeCompactionSpillRefs(ctx, qtx, sessionID, projectID, view.Messages); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	reclaimUnreferencedSpills(ctx, core, oldRefs)
	return nil
}

func validateCompactionSource(ctx context.Context, queries *db.Queries, sessionID string, view CompactionView) error {
	clock, err := queries.GetSessionTranscriptSeq(ctx, sessionID)
	if err != nil {
		return err
	}
	if clock < view.SourceSeq || clock-view.SourceSeq > messageview.MaxCompactionRevisionLag {
		return errCompactionSourceChanged
	}
	if view.CoveredThroughOrd > 0 {
		boundary, err := queries.GetMessageOrdAndTS(ctx, db.GetMessageOrdAndTSParams{SessionID: sessionID, ID: view.CoveredThroughID})
		if db.IsNoRows(err) {
			return errCompactionSourceChanged
		}
		if err != nil {
			return err
		}
		if boundary.Ord != view.CoveredThroughOrd {
			return errCompactionSourceChanged
		}
	}
	mutations, err := queries.CountCompactionSourceMutations(ctx, db.CountCompactionSourceMutationsParams{SessionID: sessionID, Ord: view.CoveredThroughOrd, Seq: view.SourceSeq})
	if err != nil {
		return err
	}
	if mutations != 0 {
		return errCompactionSourceChanged
	}
	return nil
}

// GetCompactionView returns the session's compacted view, ok=false when none exists.
func (s *sqlCompaction) GetCompactionView(ctx context.Context, sessionID string) (*CompactionView, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	return readCompactionView(ctx, s.core.queries, sessionID)
}

func readCompactionView(ctx context.Context, queries *db.Queries, sessionID string) (*CompactionView, bool, error) {
	row, err := queries.GetCompactionView(ctx, sessionID)
	if db.IsNoRows(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	view := CompactionView{
		Generation:        int(row.Generation),
		CoveredThroughOrd: row.CoveredThroughOrd,
		CoveredThroughID:  db.StringFromNull(row.CoveredThroughMessageID),
		SourceSeq:         row.SourceSeq,
		TokensBefore:      int(row.TokensBefore),
		TokensAfter:       int(row.TokensAfter),
	}
	var projection compactionProjection
	if len(row.ViewJson) > 0 && row.ViewJson[0] == '[' {
		// Canonical history rebuilds projections without a continuation contract.
		return nil, false, nil
	}
	if err := json.Unmarshal([]byte(row.ViewJson), &projection); err != nil {
		return nil, false, err
	}
	if projection.Format != 1 || (projection.Continuation != nil && projection.Continuation.Format != messageview.ContinuationFormat) {
		return nil, false, nil
	}
	if hasDamagedContinuationProjection(projection) {
		return nil, false, nil
	}
	view.Messages, view.Continuation = projection.Messages, projection.Continuation
	if t, perr := db.ParseTime(row.CreatedAt); perr == nil {
		view.CreatedAt = t
	}
	return &view, true, nil
}

// ReadHistorySnapshot reads the transcript sequence clock, active compaction
// view, covered-watermark validity, and canonical messages in one read
// transaction so projection never splices two store revisions.
func (s *sqlCompaction) ReadHistorySnapshot(ctx context.Context, sessionID string) (HistorySnapshot, error) {
	if err := ctx.Err(); err != nil {
		return HistorySnapshot{}, err
	}
	tx, err := s.core.db.BeginReadTx(ctx)
	if err != nil {
		return HistorySnapshot{}, err
	}
	defer func() { _ = tx.Rollback() }()
	qtx := s.core.queries.WithTx(tx)
	seq, err := qtx.GetSessionTranscriptSeq(ctx, sessionID)
	if err != nil {
		if db.IsNoRows(err) {
			return HistorySnapshot{}, ErrSessionNotFound
		}
		return HistorySnapshot{}, err
	}
	view, ok, err := readCompactionView(ctx, qtx, sessionID)
	if err != nil {
		return HistorySnapshot{}, err
	}
	var viewCurrent bool
	if ok && view != nil {
		vErr := validateCompactionSource(ctx, qtx, sessionID, *view)
		if vErr != nil && !errors.Is(vErr, errCompactionSourceChanged) {
			return HistorySnapshot{}, vErr
		}
		viewCurrent = vErr == nil
	} else {
		view = nil
	}
	canonical, err := ReadMessages(ctx, qtx, sessionID)
	if err != nil {
		return HistorySnapshot{}, err
	}
	if err := tx.Commit(); err != nil {
		return HistorySnapshot{}, err
	}
	return HistorySnapshot{
		TranscriptSeq: seq,
		View:          view,
		ViewCurrent:   viewCurrent,
		Canonical:     canonical,
	}, nil
}

// CompactionViewCurrent detects mutations at or below the view watermark.
func (s *sqlCompaction) CompactionViewCurrent(ctx context.Context, sessionID string, coveredThroughOrd int64, coveredThroughID string, sourceSeq int64) (bool, error) {
	err := validateCompactionSource(ctx, s.core.queries, sessionID, CompactionView{
		CoveredThroughOrd: coveredThroughOrd, CoveredThroughID: coveredThroughID, SourceSeq: sourceSeq,
	})
	if errors.Is(err, errCompactionSourceChanged) {
		return false, nil
	}
	return err == nil, err
}

func hasDamagedContinuationProjection(projection compactionProjection) bool {
	if projection.Continuation == nil || len(projection.Messages) == 0 {
		return false
	}
	hasCheckpoint := false
	hasCompactedChunk := false
	for _, msg := range projection.Messages {
		if messageview.IsCompactionSummary(msg.ContentParts) {
			return false
		}
		if msg.CompactionCheckpoint {
			hasCheckpoint = true
		}
		if msg.CompactedChunk != nil {
			hasCompactedChunk = true
			continue
		}
		for _, part := range msg.ContentParts {
			if part.Source == "compacted_chunk" {
				hasCompactedChunk = true
				break
			}
		}
	}
	return hasCheckpoint || hasCompactedChunk
}
