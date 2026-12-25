package search

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
)

// ProjectCompletedScanTx indexes what a scan found, in the transaction that
// completes it, so a scan that ends without a result leaves no rows behind.
func ProjectCompletedScanTx(ctx context.Context, tx *sql.Tx, scan *api.CodeScan, findings []api.SecurityFinding, completedAt time.Time) error {
	projectID, err := resolveScanProjectID(ctx, tx, scan.DelegationID, scan.CanonicalPath)
	if err != nil || projectID == "" {
		return err
	}
	return defaultStore.UpsertRows(ctx, tx, ProjectScanFindings(projectID, scan.ID, findings, timelayout.Format(completedAt)))
}

func resolveScanProjectID(ctx context.Context, q db.DBTX, scopeID, canonicalPath string) (string, error) {
	scopeID = strings.TrimSpace(scopeID)
	if scopeID != "" {
		var projectID string
		err := q.QueryRowContext(ctx, `
			SELECT project_id FROM sessions WHERE id = ?
		`, scopeID).Scan(&projectID)
		if err == nil {
			return strings.TrimSpace(projectID), nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
		err = q.QueryRowContext(ctx, `
			SELECT project_id FROM workers WHERE delegation_id = ? LIMIT 1
		`, scopeID).Scan(&projectID)
		if err == nil {
			return strings.TrimSpace(projectID), nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
	}
	canonicalPath = strings.TrimSpace(canonicalPath)
	if canonicalPath == "" {
		return "", nil
	}
	var projectID string
	err := q.QueryRowContext(ctx, `
		SELECT project_id FROM project_roots WHERE path = ? LIMIT 1
	`, canonicalPath).Scan(&projectID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(projectID), nil
}
