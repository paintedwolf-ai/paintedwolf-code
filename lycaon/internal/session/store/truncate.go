package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/search"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
)

func truncateMessagesTx(ctx context.Context, s *sqlCore, tx *sql.Tx, sessionID, anchorMessageID string) (int64, *api.Session, []messageSpillRef, error) {
	qtx := s.queries.WithTx(tx)
	anchorOrd, err := qtx.GetSessionMessageOrd(ctx, db.GetSessionMessageOrdParams{SessionID: sessionID, ID: anchorMessageID})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil, nil, ErrMessageNotFound
		}
		return 0, nil, nil, err
	}
	spillRows, err := qtx.ListSessionSpillRefsFromOrd(ctx, db.ListSessionSpillRefsFromOrdParams{SessionID: sessionID, Ord: anchorOrd})
	if err != nil {
		return 0, nil, nil, err
	}
	spillRefs := spillRefsFromOrdRows(spillRows)
	compactionRows, err := qtx.ListSessionCompactionSpillRefs(ctx, sessionID)
	if err != nil {
		return 0, nil, nil, err
	}
	spillRefs = append(spillRefs, spillRefsFromCompactionRows(compactionRows)...)
	if err := qtx.DeleteCompactionSpillRefs(ctx, sessionID); err != nil {
		return 0, nil, nil, err
	}
	if err := qtx.DeleteCompactionView(ctx, sessionID); err != nil {
		return 0, nil, nil, err
	}
	if err := owedresults.ReopenForRewindTx(ctx, tx, sessionID, anchorOrd); err != nil {
		return 0, nil, nil, err
	}
	pendingRows, err := qtx.ListSessionPendingCompactionSpillRefs(ctx, sessionID)
	if err != nil {
		return 0, nil, nil, err
	}
	spillRefs = append(spillRefs, spillRefsFromPendingCompactionRows(pendingRows)...)
	if err := qtx.DeletePendingCompactionSpillRefs(ctx, sessionID); err != nil {
		return 0, nil, nil, err
	}
	if err := qtx.DeletePendingCompactionEnrichment(ctx, sessionID); err != nil {
		return 0, nil, nil, err
	}
	if err := qtx.DeleteEvidenceIndexFromMessageOrd(ctx, db.DeleteEvidenceIndexFromMessageOrdParams{
		SessionID: sql.NullString{String: sessionID, Valid: true}, SessionID_2: sessionID, Ord: anchorOrd,
	}); err != nil {
		return 0, nil, nil, err
	}
	if err := search.TombstoneRemovedResults(ctx, tx, sessionID, anchorOrd); err != nil {
		return 0, nil, nil, err
	}
	if err := qtx.DeleteDraftVersionsFromMessageOrd(ctx, db.DeleteDraftVersionsFromMessageOrdParams{
		SessionID: sessionID, SessionID_2: sessionID, Ord: anchorOrd,
	}); err != nil {
		return 0, nil, nil, err
	}
	if err := qtx.AccountWorkerResultsFromSessionOrd(ctx, db.AccountWorkerResultsFromSessionOrdParams{
		OperationID: "rewind:" + anchorMessageID, AccountedAt: db.NullString(timelayout.Format(time.Now().UTC())),
		SessionID: sessionID, Ord: anchorOrd,
	}); err != nil {
		return 0, nil, nil, err
	}
	if err := qtx.UndoLandedChangesFromSessionOrd(ctx, db.UndoLandedChangesFromSessionOrdParams{
		UndoneAt: db.NullString(timelayout.Format(time.Now().UTC())), SessionID: sessionID, Ord: anchorOrd,
	}); err != nil {
		return 0, nil, nil, err
	}
	if err := qtx.DeleteTurnsFromSessionOrd(ctx, db.DeleteTurnsFromSessionOrdParams{
		TargetSessionID: sessionID, Ord: anchorOrd,
	}); err != nil {
		return 0, nil, nil, err
	}
	if err := db.ReopenShownFiresTx(ctx, tx, sessionID, anchorOrd); err != nil {
		return 0, nil, nil, err
	}
	removed, err := qtx.DeleteSessionEntriesFromOrd(ctx, db.DeleteSessionEntriesFromOrdParams{SessionID: sessionID, Ord: anchorOrd})
	if err != nil {
		return 0, nil, nil, err
	}
	if err := qtx.ClearSessionIdleDisposition(ctx, sessionID); err != nil {
		return 0, nil, nil, err
	}
	row, err := qtx.GetSession(ctx, sessionID)
	if err != nil {
		return 0, nil, nil, err
	}
	sess, err := sessionFromRow(row)
	return removed, sess, spillRefs, err
}
