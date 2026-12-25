package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// sessionChatFilesBatch bounds rows removed per statement/transaction when
	// draining detached source_chat_files after logical session deletion.
	sessionChatFilesBatch = 1024
	// outsideFileReleaseBatch bounds outside files listed and deleted per
	// statement/transaction when releasing unreferenced outside history.
	// Each file cascades ~10 rows (versions, effects, head entries, triggers),
	// keeping every statement and transaction well under the 16,384 row budget.
	outsideFileReleaseBatch = 256
)

// CrossTreeSessionDeleteError reports that deleting RootID would also remove
// sessions belonging to another chat tree via root_session_id.
type CrossTreeSessionDeleteError struct {
	RootID     string
	ForeignIDs []string
}

func (e *CrossTreeSessionDeleteError) Error() string {
	return fmt.Sprintf("deleting chat %s would remove chat(s) of another tree (%s); delete them first",
		e.RootID, strings.Join(e.ForeignIDs, ", "))
}

// DeleteSessionTreeOnly atomically removes a session tree and records any
// detached source_chat_files in session_delete_reclamations inside tx so the
// logical delete and its outbox events commit in one bounded transaction while
// physical reclamation runs in bounded post-commit batches (and resumes
// automatically on restart via store maintenance).
func DeleteSessionTreeOnly(ctx context.Context, tx *sql.Tx, rootID string) ([]string, string, error) {
	rootID = strings.TrimSpace(rootID)
	if rootID == "" {
		return nil, "", nil
	}
	ids, err := SessionDeleteSet(ctx, tx, rootID)
	if err != nil {
		return nil, "", err
	}
	return DeleteSessionTreeIDs(ctx, tx, rootID, ids)
}

// DeleteSessionTreeIDs removes rootID and the precomputed cascade set ids
// returned by SessionDeleteSet inside the same transaction.
func DeleteSessionTreeIDs(ctx context.Context, tx *sql.Tx, rootID string, ids []string) ([]string, string, error) {
	rootID = strings.TrimSpace(rootID)
	if rootID == "" || len(ids) == 0 {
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
		// Durably record pending physical reclamation before removing the session
		// row so an interrupted post-commit drain resumes automatically on restart.
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO session_delete_reclamations (session_id, project_id)
			SELECT ?, ?
			WHERE EXISTS (SELECT 1 FROM source_chat_files WHERE session_id = ?)`,
			id, projectID, id); err != nil {
			return nil, "", fmt.Errorf("record session delete reclamation: %w", err)
		}
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, rootID)
	if err != nil {
		return nil, "", fmt.Errorf("delete session: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, "", nil
	}
	// Always record a reclamation obligation for the deleted root session even
	// when it has zero source_chat_files rows so foreground delete and restart
	// maintenance both preserve the unconditional outside-file release contract.
	if _, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO session_delete_reclamations (session_id, project_id)
		VALUES (?, ?)`,
		rootID, projectID); err != nil {
		return nil, "", fmt.Errorf("record root session delete reclamation: %w", err)
	}
	return ids, projectID, nil
}

func clearSessionDeleteReclamations(ctx context.Context, dbtx DBTX, sessionIDs []string) error {
	if len(sessionIDs) == 0 {
		return nil
	}
	placeholders := INPlaceholders(len(sessionIDs))
	// #nosec G202 -- placeholders is a generated "?,?,..." string, not interpolated input.
	_, err := dbtx.ExecContext(ctx, `DELETE FROM session_delete_reclamations WHERE session_id IN (`+placeholders+`)`, stringArgs(sessionIDs)...)
	return err
}

func deleteSessionChatFilesBatch(ctx context.Context, database DBTX, sessionID string) (int64, error) {
	const query = `
		DELETE FROM source_chat_files
		WHERE (session_id, file_id) IN (
			SELECT session_id, file_id FROM source_chat_files
			WHERE session_id = ?
			LIMIT ?
		)`
	res, err := database.ExecContext(ctx, query, sessionID, sessionChatFilesBatch)
	if err != nil {
		return 0, fmt.Errorf("delete session chat files: %w", err)
	}
	return res.RowsAffected()
}

// deleteSessionChatFilesBatched removes detached source_chat_files rows for
// sessionIDs in bounded statements.
func deleteSessionChatFilesBatched(ctx context.Context, database DBTX, sessionIDs []string) error {
	for _, sessionID := range sessionIDs {
		for {
			deleted, err := deleteSessionChatFilesBatch(ctx, database, sessionID)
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

// ReclaimDeletedSessionsForProject drains all pending session_delete_reclamations
// rows belonging to projectID in bounded batches using primary-key cursor order.
func ReclaimDeletedSessionsForProject(ctx context.Context, database Handle, projectID string) error {
	for {
		sessionIDs, err := queryStringColumn(ctx, database, `
			SELECT session_id FROM session_delete_reclamations
			WHERE project_id = ?
			ORDER BY session_id
			LIMIT 64`, projectID)
		if err != nil {
			return fmt.Errorf("list pending session delete reclamations: %w", err)
		}
		if len(sessionIDs) == 0 {
			return nil
		}
		if err := deleteSessionChatFilesBatched(ctx, database, sessionIDs); err != nil {
			return err
		}
		if err := ReleaseOutsideFilesBatched(ctx, database, projectID); err != nil {
			return err
		}
		if err := clearSessionDeleteReclamations(ctx, database, sessionIDs); err != nil {
			return err
		}
	}
}

// ReclaimDeletedSessionsStep executes one bounded physical-reclamation batch
// for the oldest pending row in session_delete_reclamations. Store maintenance
// calls this on every pass so interrupted post-commit reclamation resumes
// automatically across restarts without retrying Delete.
func ReclaimDeletedSessionsStep(ctx context.Context, database Handle) (int64, error) {
	var (
		sessionID string
		projectID string
	)
	err := database.QueryRowContext(ctx, `
		SELECT session_id, project_id FROM session_delete_reclamations
		ORDER BY session_id LIMIT 1`).Scan(&sessionID, &projectID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read pending session delete reclamation: %w", err)
	}
	// Step 1: drain one bounded batch of detached source_chat_files for sessionID.
	deletedChatFiles, err := deleteSessionChatFilesBatch(ctx, database, sessionID)
	if err != nil {
		return 0, err
	}
	if deletedChatFiles > 0 {
		return deletedChatFiles, nil
	}
	// Step 2: drain one bounded batch of unreferenced outside files for projectID.
	var deletedOutside int
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	batch, _, err := listReleasedOutsideFilesBatch(ctx, tx, projectID, outsideFileCursor{}, false, outsideFileReleaseBatch)
	if err != nil {
		return 0, err
	}
	if len(batch) > 0 {
		if err := deleteReleasedOutsideFileBatch(ctx, tx, projectID, batch); err != nil {
			return 0, err
		}
		deletedOutside = len(batch)
	} else {
		// Step 3: no detached chat files and no unreferenced outside files remain.
		if _, err := tx.ExecContext(ctx, `DELETE FROM session_delete_reclamations WHERE session_id = ?`, sessionID); err != nil {
			return 0, fmt.Errorf("complete session delete reclamation: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if deletedOutside > 0 {
		return int64(deletedOutside), nil
	}
	return 1, nil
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
func ReleaseOutsideFilesBatched(ctx context.Context, store Handle, projectID string) error {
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
			  AND NOT EXISTS (SELECT 1 FROM source_chat_files c JOIN sessions s ON s.id = c.session_id WHERE c.file_id = h.file_id)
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
			  AND NOT EXISTS (SELECT 1 FROM source_chat_files c JOIN sessions s ON s.id = c.session_id WHERE c.file_id = h.file_id)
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

// sessionDeleteSetQuery finds every session that DELETE FROM sessions WHERE id = ?
// will cascade-remove via either parent_session_id or root_session_id, marking
// whether each row is reachable through parent_session_id from the target root.
const sessionDeleteSetQuery = `
		WITH RECURSIVE cascade(id, in_parent_tree) AS (
		    SELECT sessions.id, 1 FROM sessions WHERE sessions.id = ?
		    UNION
		    SELECT s.id, CASE WHEN c.in_parent_tree = 1 AND s.parent_session_id = c.id THEN 1 ELSE 0 END
		    FROM sessions s
		    JOIN cascade c ON s.parent_session_id = c.id OR s.root_session_id = c.id
		)
		SELECT id, MAX(in_parent_tree) AS in_parent_tree
		FROM cascade
		GROUP BY id
		ORDER BY CASE WHEN id = ? THEN 0 ELSE 1 END, id`

// SessionDeleteSet returns the exact set of sessions that deleting rootID will
// remove inside tx. If any session in that cascade belongs to another tree
// (pulled in only through root_session_id), it refuses with
// CrossTreeSessionDeleteError naming those sessions.
func SessionDeleteSet(ctx context.Context, tx DBTX, rootID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, sessionDeleteSetQuery, rootID, rootID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids, foreign []string
	for rows.Next() {
		var (
			id           string
			inParentTree int
		)
		if err := rows.Scan(&id, &inParentTree); err != nil {
			return nil, err
		}
		ids = append(ids, id)
		if inParentTree == 0 {
			foreign = append(foreign, id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(foreign) > 0 {
		return nil, &CrossTreeSessionDeleteError{RootID: rootID, ForeignIDs: foreign}
	}
	return ids, nil
}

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
