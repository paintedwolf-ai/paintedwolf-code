package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
)

// MintWatchMatchReceiptTx mints one watch_match evidence record inside the
// caller's transaction so the match row and its ledger receipt commit together.
func (e *sqlEvidence) MintWatchMatchReceiptTx(ctx context.Context, tx *sql.Tx, sessionID, projectID, delivered string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if e == nil || e.core == nil || tx == nil {
		return "", fmt.Errorf("session: watch match receipt mint requires store and transaction")
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return "", fmt.Errorf("session: watch match receipt mint requires session_id")
	}
	qtx := e.core.queries.WithTx(tx)
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		var err error
		projectID, err = qtx.GetSessionProjectID(ctx, sessionID)
		if err != nil {
			return "", fmt.Errorf("resolve watch match project: %w", err)
		}
	}
	ordinal, err := nextEvidenceOrdinal(ctx, qtx, sessionID, evidence.KindWatchMatch)
	if err != nil {
		return "", err
	}
	rec := evidence.NewWatchMatchRecord(ordinal, delivered)
	if _, err := writeEvidenceRecord(ctx, qtx, e.core.dataDir, sessionID, projectID, rec); err != nil {
		return "", err
	}
	return rec.Handle, nil
}
