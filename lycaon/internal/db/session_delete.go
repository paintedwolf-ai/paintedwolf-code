package db

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

const (
	// sessionChatFilesBatch bounds rows removed per statement/transaction when
	// draining source_chat_files before deleting a session row.
	sessionChatFilesBatch = 1024
	// outsideFileReleaseBatch bounds outside files listed and deleted per
	// statement/transaction when releasing unreferenced outside history.
	// Each file cascades ~10 rows (versions, effects, head entries, triggers),
	// keeping every statement and transaction well under the 16,384 row budget.
	outsideFileReleaseBatch = 256
)

// DeleteSessionTree removes a session tree, its rows without foreign-key
// cascades, and any outside files left unreferenced.
func DeleteSessionTree(ctx context.Context, tx *sql.Tx, rootID string) ([]string, error) {
	ids, projectID, err := DeleteSessionTreeOnly(ctx, tx, rootID)
	if err != nil || len(ids) == 0 {
		return ids, err
	}
	if err := ReleaseOutsideFiles(ctx, New(tx), projectID); err != nil {
		return nil, fmt.Errorf("release outside files: %w", err)
	}
	return ids, nil
}

// DeleteSessionTreeOnly removes a session tree and its rows without foreign-key
// cascades, leaving outside-file reclamation to ReleaseOutsideFilesBatched so
// the caller can commit the session deletion in a bounded transaction first.
func DeleteSessionTreeOnly(ctx context.Context, tx *sql.Tx, rootID string) ([]string, string, error) {
	rootID = strings.TrimSpace(rootID)
	if rootID == "" {
		return nil, "", nil
	}
	ids, err := SessionTreeIDs(ctx, tx, rootID)
	if err != nil {
		return nil, "", err
	}
	if len(ids) == 0 {
		return nil, "", nil
	}
	var projectID string
	if err := tx.QueryRowContext(ctx, `SELECT project_id FROM sessions WHERE id = ?`, rootID).Scan(&projectID); err != nil {
		return nil, "", fmt.Errorf("session project: %w", err)
	}
	now := time.Now().UTC()
	for _, id := range ids {
		if err := deleteSessionOwnedRows(ctx, tx, id, now); err != nil {
			return nil, "", err
		}
	}
	if err := DeleteSessionChatFilesBatched(ctx, tx, ids); err != nil {
		return nil, "", err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, rootID)
	if err != nil {
		return nil, "", fmt.Errorf("delete session: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, "", nil
	}
	return ids, projectID, nil
}

// DeleteSessionChatFilesBatched removes source_chat_files rows for sessionIDs
// in bounded statements so deleting the parent session row never triggers an
// unbounded ON DELETE CASCADE. When database is a *Store, each batch commits in
// its own short transaction.
func DeleteSessionChatFilesBatched(ctx context.Context, database DBTX, sessionIDs []string) error {
	const query = `
		DELETE FROM source_chat_files
		WHERE (session_id, file_id) IN (
			SELECT session_id, file_id FROM source_chat_files
			WHERE session_id = ?
			LIMIT ?
		)`
	for _, sessionID := range sessionIDs {
		for {
			res, err := database.ExecContext(ctx, query, sessionID, sessionChatFilesBatch)
			if err != nil {
				return fmt.Errorf("delete session chat files: %w", err)
			}
			deleted, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if deleted == 0 {
				break
			}
		}
	}
	return nil
}

// ReleaseOutsideFiles deletes the history of outside files nothing holds any
// longer, together with operations left without effects or versions, in bounded
// batches within the caller's DBTX.
func ReleaseOutsideFiles(ctx context.Context, q *Queries, projectID string) error {
	for {
		deleted, err := releaseOutsideFilesPass(ctx, func(fn func(DBTX) error) error {
			return fn(q.db)
		}, projectID)
		if err != nil {
			return err
		}
		if deleted == 0 {
			return nil
		}
	}
}

// ReleaseOutsideFilesBatched deletes the history of outside files nothing holds
// any longer, committing each bounded batch in its own transaction so deleting
// a large outside-file set stays within per-transaction row limits and resumes
// cleanly after interruption.
func ReleaseOutsideFilesBatched(ctx context.Context, store ReadHandle, projectID string) error {
	for {
		deleted, err := releaseOutsideFilesPass(ctx, func(fn func(DBTX) error) error {
			tx, err := store.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback() }()
			if err := fn(tx); err != nil {
				return err
			}
			return tx.Commit()
		}, projectID)
		if err != nil {
			return err
		}
		if deleted == 0 {
			return nil
		}
	}
}

type outsideFileCursor struct {
	branchID string
	fileID   string
}

// releaseOutsideFilesPass sweeps all currently releasable outside files for
// projectID in primary-key cursor order, executing each batch through runBatch.
// Returning deleted > 0 prompts another pass in case removing a file unblocked
// an earlier file whose versions derived from it.
func releaseOutsideFilesPass(ctx context.Context, runBatch func(func(DBTX) error) error, projectID string) (int, error) {
	var (
		cursor       outsideFileCursor
		hasCursor    bool
		totalDeleted int
	)
	for {
		var batchCount int
		err := runBatch(func(dbtx DBTX) error {
			batch, nextCursor, err := listReleasedOutsideFilesBatch(ctx, dbtx, projectID, cursor, hasCursor, outsideFileReleaseBatch)
			if err != nil {
				return err
			}
			if len(batch) == 0 {
				return nil
			}
			cursor, hasCursor = nextCursor, true
			if err := deleteReleasedOutsideFileBatch(ctx, dbtx, projectID, batch); err != nil {
				return err
			}
			batchCount = len(batch)
			return nil
		})
		if err != nil {
			return totalDeleted, err
		}
		if batchCount == 0 {
			return totalDeleted, nil
		}
		totalDeleted += batchCount
	}
}

func listReleasedOutsideFilesBatch(
	ctx context.Context,
	dbtx DBTX,
	projectID string,
	cursor outsideFileCursor,
	hasCursor bool,
	limit int,
) ([]string, outsideFileCursor, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if hasCursor {
		rows, err = dbtx.QueryContext(ctx, `
			SELECT h.branch_id, h.file_id
			FROM source_head_entries h
			JOIN project_roots r ON r.id = h.root_id
			WHERE h.project_id = ?
			  AND r.kind = 'outside'
			  AND (h.branch_id > ? OR (h.branch_id = ? AND h.file_id > ?))
			  AND NOT EXISTS (SELECT 1 FROM source_chat_files c WHERE c.file_id = h.file_id)
			  AND NOT EXISTS (SELECT 1 FROM editor_documents d WHERE d.file_id = h.file_id)
			  AND NOT EXISTS (
			    SELECT 1 FROM source_versions mine JOIN source_versions other
			        ON other.derived_from_version_id = mine.id OR other.parent_version_id = mine.id
			    WHERE mine.file_id = h.file_id AND other.file_id != h.file_id
			  )
			ORDER BY h.branch_id, h.file_id
			LIMIT ?`, projectID, cursor.branchID, cursor.branchID, cursor.fileID, limit)
	} else {
		rows, err = dbtx.QueryContext(ctx, `
			SELECT h.branch_id, h.file_id
			FROM source_head_entries h
			JOIN project_roots r ON r.id = h.root_id
			WHERE h.project_id = ?
			  AND r.kind = 'outside'
			  AND NOT EXISTS (SELECT 1 FROM source_chat_files c WHERE c.file_id = h.file_id)
			  AND NOT EXISTS (SELECT 1 FROM editor_documents d WHERE d.file_id = h.file_id)
			  AND NOT EXISTS (
			    SELECT 1 FROM source_versions mine JOIN source_versions other
			        ON other.derived_from_version_id = mine.id OR other.parent_version_id = mine.id
			    WHERE mine.file_id = h.file_id AND other.file_id != h.file_id
			  )
			ORDER BY h.branch_id, h.file_id
			LIMIT ?`, projectID, limit)
	}
	if err != nil {
		return nil, outsideFileCursor{}, err
	}
	defer func() { _ = rows.Close() }()
	seen := make(map[string]struct{}, limit)
	fileIDs := make([]string, 0, limit)
	var last outsideFileCursor
	for rows.Next() {
		var branchID, fileID string
		if err := rows.Scan(&branchID, &fileID); err != nil {
			return nil, outsideFileCursor{}, err
		}
		last = outsideFileCursor{branchID: branchID, fileID: fileID}
		if _, dup := seen[fileID]; !dup {
			seen[fileID] = struct{}{}
			fileIDs = append(fileIDs, fileID)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, outsideFileCursor{}, err
	}
	return fileIDs, last, nil
}

func deleteReleasedOutsideFileBatch(ctx context.Context, dbtx DBTX, projectID string, fileIDs []string) error {
	if len(fileIDs) == 0 {
		return nil
	}
	placeholders := INPlaceholders(len(fileIDs))
	fileArgs := stringArgs(fileIDs)
	opArgs := make([]any, 0, 2*len(fileArgs))
	opArgs = append(opArgs, fileArgs...)
	opArgs = append(opArgs, fileArgs...)
	// #nosec G202 -- placeholders is a generated "?,?,..." string, not interpolated input.
	opIDs, err := queryStringColumn(ctx, dbtx, `
		SELECT e.operation_id FROM source_effects e WHERE e.file_id IN (`+placeholders+`)
		UNION
		SELECT v.operation_id FROM source_versions v WHERE v.file_id IN (`+placeholders+`) AND v.operation_id IS NOT NULL`, opArgs...)
	if err != nil {
		return err
	}
	delArgs := make([]any, 0, 1+len(fileArgs))
	delArgs = append(delArgs, projectID)
	delArgs = append(delArgs, fileArgs...)
	// #nosec G202 -- placeholders is a generated "?,?,..." string, not interpolated input.
	if _, err := dbtx.ExecContext(ctx, `DELETE FROM source_files WHERE project_id = ? AND id IN (`+placeholders+`)`, delArgs...); err != nil {
		return err
	}
	if len(opIDs) == 0 {
		return nil
	}
	opPlaceholders := INPlaceholders(len(opIDs))
	// #nosec G202 -- opPlaceholders is a generated "?,?,..." string, not interpolated input.
	_, err = dbtx.ExecContext(ctx, `
		DELETE FROM source_operations
		WHERE id IN (`+opPlaceholders+`)
		  AND NOT EXISTS (SELECT 1 FROM source_effects e WHERE e.operation_id = source_operations.id)
		  AND NOT EXISTS (SELECT 1 FROM source_versions v WHERE v.operation_id = source_operations.id)`, stringArgs(opIDs)...)
	return err
}

// sessionTreeQuery returns a root session and its descendants.
const sessionTreeQuery = `
		WITH RECURSIVE session_tree(id) AS (
		    SELECT sessions.id FROM sessions WHERE sessions.id = ?
		    UNION
		    SELECT s.id FROM sessions s
		    JOIN session_tree parent ON s.parent_session_id = parent.id
		)
		SELECT session_tree.id FROM session_tree`

// SessionTreeIDs returns rootID followed by every descendant session id.
func SessionTreeIDs(ctx context.Context, tx DBTX, rootID string) ([]string, error) {
	return queryStringColumn(ctx, tx, sessionTreeQuery, rootID)
}

// deleteSessionOwnedRows removes one session's rows that outlive it by default.
func deleteSessionOwnedRows(ctx context.Context, tx *sql.Tx, sessionID string, now time.Time) error {
	// Job and attempt audit rows outlive a chat. Failed partial results
	// contain the owner's worklog and accepted report and share its lifetime.
	if _, err := tx.ExecContext(ctx, `UPDATE worker_results SET result_json=NULL WHERE status='failed' AND result_json IS NOT NULL AND worker_job_id IN (SELECT id FROM worker_jobs WHERE parent_session_id=?)`, sessionID); err != nil {
		return fmt.Errorf("retire failed round result: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE worker_jobs SET result_json=NULL WHERE parent_session_id=? AND status='failed' AND result_json IS NOT NULL`, sessionID); err != nil {
		return fmt.Errorf("retire failed worker result: %w", err)
	}
	// Tombstone the search projection while preserving stable evidence handles.
	if _, err := tx.ExecContext(ctx, `
		UPDATE evidence_index
		SET tombstoned = 1,
		    snippet = NULL,
		    path = NULL,
		    line = NULL,
		    url = NULL,
		    source_ref = NULL,
		    check_id = NULL
		WHERE session_id = ? AND tombstoned = 0
	`, sessionID); err != nil {
		return fmt.Errorf("tombstone session search projection: %w", err)
	}
	// Revoke grants before deleting their authorizing session.
	if _, err := RevokeBlueprintApprovalsForSession(ctx, tx, sessionID, now); err != nil {
		return err
	}
	runIDs, err := queryStringColumn(ctx, tx, `SELECT id FROM workflow_runs WHERE session_id = ?`, sessionID)
	if err != nil {
		return err
	}
	return deleteWorkflowRuns(ctx, tx, runIDs)
}

// deleteWorkflowRuns deletes a session's workflow runs and their messages.
// Child runs share their parent's session, so runIDs is a closed set.
// Messages go first: deleting runs sets their workflow_run_id to NULL.
func deleteWorkflowRuns(ctx context.Context, tx *sql.Tx, runIDs []string) error {
	if len(runIDs) == 0 {
		return nil
	}
	placeholders := INPlaceholders(len(runIDs))
	// #nosec G202 -- placeholders is a generated "?,?,..." string, not
	// interpolated input; every id is bound through stringArgs.
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM session_entries
		WHERE id IN (
		    SELECT message.id FROM messages message
		    WHERE message.workflow_run_id IN (`+placeholders+`)
		)
	`, stringArgs(runIDs)...); err != nil {
		return fmt.Errorf("delete workflow run messages: %w", err)
	}
	// #nosec G202 -- see above.
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM workflow_runs WHERE id IN (`+placeholders+`)
	`, stringArgs(runIDs)...); err != nil {
		return fmt.Errorf("delete workflow_runs: %w", err)
	}
	return nil
}

func queryStringColumn(ctx context.Context, tx DBTX, query string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func stringArgs(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}
