package db

import (
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func seedOutsideSessionFiles(t *testing.T, store *Store, projectID, outsideRootID, sessionID string, count int, prefix string) []string {
	t.Helper()
	const now = "2026-12-06T00:00:00Z"
	dirID := prefix + "-dir"
	_, err := store.ExecContext(t.Context(), `
		INSERT OR IGNORE INTO source_directories (id, project_id, root_id, parent_id, name, present, ordinal, observed_ts)
		VALUES (?, ?, ?, NULL, '', 1, 0, ?)`, dirID, projectID, outsideRootID, now)
	testutil.FailErr(t, "insert outside root directory", err)

	tx, err := store.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin outside seed tx", err)
	defer func() { _ = tx.Rollback() }()

	fileIDs := make([]string, 0, count)
	for i := range count {
		opID := fmt.Sprintf("%s-op-%d", prefix, i/100)
		if i%100 == 0 {
			_, err := tx.ExecContext(t.Context(), `
				INSERT OR IGNORE INTO source_operations (id, project_id, origin, cause, session_id, capture_quality, started_ts, committed_ts)
				VALUES (?, ?, 'agent', 'seed', ?, 'exact', ?, ?)`, opID, projectID, sessionID, now, now)
			testutil.FailErr(t, "insert source operation", err)
		}
		fileID := fmt.Sprintf("%s-file-%05d", prefix, i)
		verID := fmt.Sprintf("%s-ver-%05d", prefix, i)
		effID := fmt.Sprintf("%s-eff-%05d", prefix, i)
		name := fmt.Sprintf("%s-f-%05d.txt", prefix, i)
		_, err := tx.ExecContext(t.Context(), `
			INSERT INTO source_files (id, project_id, entry_kind, created_ts)
			VALUES (?, ?, 'file', ?)`, fileID, projectID, now)
		testutil.FailErr(t, "insert source file", err)
		_, err = tx.ExecContext(t.Context(), `
			INSERT INTO source_versions (id, file_id, project_id, operation_id, root_id, path, state, content_sha256, byte_size, capture_state, capture_quality, created_ts, seq)
			VALUES (?, ?, ?, ?, ?, ?, 'content', ?, 4, 'metadata_only', 'exact', ?, ?)`,
			verID, fileID, projectID, opID, outsideRootID, name, fmt.Sprintf("%064x", i+1), now, i+1)
		testutil.FailErr(t, "insert source version", err)
		_, err = tx.ExecContext(t.Context(), `
			INSERT INTO source_effects (id, project_id, operation_id, file_id, after_version_id, root_id, path, op, entry_kind, ordinal, created_ts)
			VALUES (?, ?, ?, ?, ?, ?, ?, 'create', 'file', ?, ?)`,
			effID, projectID, opID, fileID, verID, outsideRootID, name, i+1, now)
		testutil.FailErr(t, "insert source effect", err)
		_, err = tx.ExecContext(t.Context(), `
			INSERT INTO source_head_entries (project_id, branch_id, file_id, version_id, root_id, directory_id, name, state, content_sha256, ordinal, observed_ts)
			VALUES (?, '', ?, ?, ?, ?, ?, 'content', ?, ?, ?)`,
			projectID, fileID, verID, outsideRootID, dirID, name, fmt.Sprintf("%064x", i+1), i+1, now)
		testutil.FailErr(t, "insert source head entry", err)
		_, err = tx.ExecContext(t.Context(), `
			INSERT INTO source_chat_files (session_id, file_id, changed, read, opened, first_ts, last_ts)
			VALUES (?, ?, 1, 0, 0, ?, ?)`, sessionID, fileID, now, now)
		testutil.FailErr(t, "insert source chat file", err)
		fileIDs = append(fileIDs, fileID)
	}
	testutil.FailErr(t, "commit outside seed tx", tx.Commit())
	return fileIDs
}

func TestDeleteSessionTreeBatchedBoundsWorkOnLargeOutsideHistory(t *testing.T) {
	store := openTestDB(t)
	ctx := t.Context()
	const (
		projectID = "proj-outside-scale"
		delSess   = "sess-outside-delete"
		keepSess  = "sess-outside-keep"
		now       = "2026-12-06T00:00:00Z"
		stepLimit = 16_384
	)
	testdbseed.InsertProject(t, store, projectID)
	outsideRootID, err := New(store).GetProjectOutsideRootID(ctx, projectID)
	testutil.FailErr(t, "get outside root", err)
	testdbseed.InsertSession(t, store, delSess, projectID)
	testdbseed.InsertSession(t, store, keepSess, projectID)

	const totalFiles = 2*sessionChatFilesBatch + 300
	fileIDs := seedOutsideSessionFiles(t, store, projectID, outsideRootID, delSess, totalFiles, "o1")
	const sharedCount = 5
	for _, fid := range fileIDs[:sharedCount] {
		_, err := store.ExecContext(ctx, `
			INSERT INTO source_chat_files (session_id, file_id, changed, read, opened, first_ts, last_ts)
			VALUES (?, ?, 0, 1, 0, ?, ?)`, keepSess, fid, now, now)
		testutil.FailErr(t, "share outside file with kept session", err)
	}

	var tally WorkTally
	wctx := WithWorkTally(ctx, &tally)

	// Atomic logical delete tx: zero pre-commit chat-file removal.
	tx, err := store.BeginTx(wctx, nil)
	testutil.FailErr(t, "begin session delete tx", err)
	removed, gotProject, err := DeleteSessionTreeOnly(wctx, tx, delSess)
	testutil.FailErr(t, "delete session tree only", err)
	testutil.FailErr(t, "commit session delete tx", tx.Commit())
	if len(removed) != 1 || gotProject != projectID {
		t.Fatalf("removed=%v project=%q, want [%s] %q", removed, gotProject, delSess, projectID)
	}
	testutil.FailErr(t, "reclaim deleted session for project", ReclaimDeletedSessionsForProject(wctx, store, gotProject))

	w := tally.Work()
	if w.PeakStatementRowsChanged > stepLimit {
		t.Fatalf("peak_statement_rows_changed = %d, exceeds %d", w.PeakStatementRowsChanged, stepLimit)
	}
	if w.PeakTransactionRowsChanged > stepLimit {
		t.Fatalf("peak_transaction_rows_changed = %d, exceeds %d", w.PeakTransactionRowsChanged, stepLimit)
	}
	if w.PeakStatementRowsReturned > stepLimit {
		t.Fatalf("peak_statement_rows_returned = %d, exceeds %d", w.PeakStatementRowsReturned, stepLimit)
	}

	var remainingFiles, remainingChatFiles, pendingReclaims int
	testutil.FailErr(t, "count remaining files", store.QueryRowContext(ctx, `SELECT count(*) FROM source_files WHERE project_id = ?`, projectID).Scan(&remainingFiles))
	testutil.FailErr(t, "count remaining deleted-session chat files", store.QueryRowContext(ctx, `SELECT count(*) FROM source_chat_files WHERE session_id = ?`, delSess).Scan(&remainingChatFiles))
	testutil.FailErr(t, "count pending reclamations", store.QueryRowContext(ctx, `SELECT count(*) FROM session_delete_reclamations WHERE project_id = ?`, projectID).Scan(&pendingReclaims))
	if remainingFiles != sharedCount {
		t.Fatalf("remaining outside source_files = %d, want %d shared files", remainingFiles, sharedCount)
	}
	if remainingChatFiles != 0 || pendingReclaims != 0 {
		t.Fatalf("remaining chat_files=%d pending_reclaims=%d, want 0/0", remainingChatFiles, pendingReclaims)
	}
}

func TestDeleteSessionOutsideFilesRollbackAndMaintenanceRecovery(t *testing.T) {
	store := openTestDB(t)
	ctx := t.Context()
	const (
		projectID = "proj-outside-recover"
		sessID    = "sess-outside-recover"
		liveSess  = "sess-outside-live"
		now       = "2026-12-06T00:00:00Z"
	)
	testdbseed.InsertProject(t, store, projectID)
	outsideRootID, err := New(store).GetProjectOutsideRootID(ctx, projectID)
	testutil.FailErr(t, "get outside root", err)
	testdbseed.InsertSession(t, store, sessID, projectID)
	testdbseed.InsertSession(t, store, liveSess, projectID)
	fileIDs := seedOutsideSessionFiles(t, store, projectID, outsideRootID, sessID, outsideFileReleaseBatch+50, "rec")

	// 1. Rollback BEFORE logical commit: live session and ALL source_chat_files stay intact,
	//    and independent outside-file cleanup must NOT reclaim any of its history.
	tx, err := store.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin rolled-back delete tx", err)
	_, _, err = DeleteSessionTreeOnly(ctx, tx, sessID)
	testutil.FailErr(t, "delete session tree only before rollback", err)
	testutil.FailErr(t, "rollback delete tx", tx.Rollback())

	testutil.FailErr(t, "independent outside release after rollback", ReleaseOutsideFilesBatched(ctx, store, projectID))
	var filesAfterRollback, chatRefsAfterRollback int
	testutil.FailErr(t, "count files after rollback", store.QueryRowContext(ctx, `SELECT count(*) FROM source_files WHERE project_id = ?`, projectID).Scan(&filesAfterRollback))
	testutil.FailErr(t, "count chat refs after rollback", store.QueryRowContext(ctx, `SELECT count(*) FROM source_chat_files WHERE session_id = ?`, sessID).Scan(&chatRefsAfterRollback))
	if filesAfterRollback != len(fileIDs) || chatRefsAfterRollback != len(fileIDs) {
		t.Fatalf("rollback lost state: files=%d refs=%d, want %d", filesAfterRollback, chatRefsAfterRollback, len(fileIDs))
	}

	// 2. Commit logical delete, then simulate crash BEFORE physical reclamation.
	tx, err = store.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin committed delete tx", err)
	_, _, err = DeleteSessionTreeOnly(ctx, tx, sessID)
	testutil.FailErr(t, "delete session tree only", err)
	testutil.FailErr(t, "commit delete tx", tx.Commit())

	// Overlapping live reference added while tombstoned session awaits reclamation:
	// the live session's reference must protect that file from reclamation.
	keptFile := fileIDs[0]
	_, err = store.ExecContext(ctx, `
		INSERT INTO source_chat_files (session_id, file_id, changed, read, opened, first_ts, last_ts)
		VALUES (?, ?, 0, 1, 0, ?, ?)`, liveSess, keptFile, now, now)
	testutil.FailErr(t, "add overlapping live reference", err)

	// 3. Recovery via store maintenance passes (no retry of Delete required).
	cfg := DefaultRetention()
	cfg.Enabled = true
	cfg.IncrementalVacuumMinFreelistPages = 0
	var totalReclaimed int64
	for range 20 {
		rep, err := RunMaintenancePass(ctx, store, cfg, true)
		testutil.FailErr(t, "maintenance reclamation pass", err)
		totalReclaimed += rep.DeletedSessionReclamations
		if rep.DeletedSessionReclamations == 0 {
			break
		}
	}
	if totalReclaimed == 0 {
		t.Fatal("expected maintenance passes to reclaim pending deleted session rows")
	}

	var filesAfter, delRefsAfter, liveRefsAfter, pendingAfter int
	testutil.FailErr(t, "count files after maintenance", store.QueryRowContext(ctx, `SELECT count(*) FROM source_files WHERE project_id = ?`, projectID).Scan(&filesAfter))
	testutil.FailErr(t, "count deleted-session refs after maintenance", store.QueryRowContext(ctx, `SELECT count(*) FROM source_chat_files WHERE session_id = ?`, sessID).Scan(&delRefsAfter))
	testutil.FailErr(t, "count live-session refs after maintenance", store.QueryRowContext(ctx, `SELECT count(*) FROM source_chat_files WHERE session_id = ?`, liveSess).Scan(&liveRefsAfter))
	testutil.FailErr(t, "count pending reclamations after maintenance", store.QueryRowContext(ctx, `SELECT count(*) FROM session_delete_reclamations WHERE project_id = ?`, projectID).Scan(&pendingAfter))
	if filesAfter != 1 || delRefsAfter != 0 || liveRefsAfter != 1 || pendingAfter != 0 {
		t.Fatalf("after maintenance: files=%d delRefs=%d liveRefs=%d pending=%d, want 1/0/1/0",
			filesAfter, delRefsAfter, liveRefsAfter, pendingAfter)
	}
}
