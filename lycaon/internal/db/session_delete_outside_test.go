package db

import (
	"context"
	"fmt"
	"path/filepath"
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
	testutil.FailErr(t, "read outside root directory", store.QueryRowContext(t.Context(), `
		SELECT id FROM source_directories WHERE project_id = ? AND branch_id = '' AND root_id = ? AND parent_id IS NULL`,
		projectID, outsideRootID).Scan(&dirID))

	tx, err := store.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin outside seed tx", err)
	defer func() { _ = tx.Rollback() }()

	var lastSeq int
	testutil.FailErr(t, "read last version sequence", tx.QueryRowContext(t.Context(), `SELECT coalesce(max(seq), 0) FROM source_versions WHERE project_id = ?`, projectID).Scan(&lastSeq))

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
			verID, fileID, projectID, opID, outsideRootID, name, fmt.Sprintf("%064x", i+1), now, lastSeq+i+1)
		testutil.FailErr(t, "insert source version", err)
		_, err = tx.ExecContext(t.Context(), `
			INSERT INTO source_effects (id, project_id, operation_id, file_id, after_version_id, root_id, path, op, entry_kind, ordinal, created_ts)
			VALUES (?, ?, ?, ?, ?, ?, ?, 'create', 'file', ?, ?)`,
			effID, projectID, opID, fileID, verID, outsideRootID, name, lastSeq+i+1, now)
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
		if !rep.HasRowProgress() {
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

func TestMaintenancePassBoundsAndFairProgressWithPendingDeletedSession(t *testing.T) {
	store := openTestDB(t)
	ctx := t.Context()
	const (
		projectID     = "proj-maint-fair"
		sessID        = "sess-maint-fair"
		stepLimit     = 16_384
		agedJournalN  = DefaultRetentionBatchSize + 100
		totalFiles    = 2*sessionChatFilesBatch + 300
		agedTimestamp = "2020-01-01T00:00:00Z"
	)
	testdbseed.InsertProject(t, store, projectID)
	outsideRootID, err := New(store).GetProjectOutsideRootID(ctx, projectID)
	testutil.FailErr(t, "get outside root", err)
	testdbseed.InsertSession(t, store, sessID, projectID)
	seedOutsideSessionFiles(t, store, projectID, outsideRootID, sessID, totalFiles, "mf")

	// Seed concurrent other maintenance work (aged settled project_removals).
	tx, err := store.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin journal seed tx", err)
	for i := range agedJournalN {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO project_removals (operation_id, project_id, request_json, result_json, settled, created_at)
			VALUES (?, ?, '{}', '{}', 1, ?)`, fmt.Sprintf("rm-%05d", i), projectID, agedTimestamp)
		testutil.FailErr(t, "insert aged project_removal", err)
	}
	testutil.FailErr(t, "commit journal seed tx", tx.Commit())

	// Commit atomic logical delete without running post-commit physical reclamation.
	tx, err = store.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin logical delete tx", err)
	_, _, err = DeleteSessionTreeOnly(ctx, tx, sessID)
	testutil.FailErr(t, "delete session tree only", err)
	testutil.FailErr(t, "commit logical delete tx", tx.Commit())

	cfg := DefaultRetention()
	cfg.Enabled = true
	cfg.IncrementalVacuumMinFreelistPages = 1

	var (
		passes             int
		maxPassStatements  int64
		maxPassRowsChanged int64
		maxPeakStmtRows    int64
		maxPeakTxRows      int64
		maxPeakReturned    int64
	)
	for pass := 1; pass <= 30; pass++ {
		var tally WorkTally
		rep, err := RunMaintenancePass(WithWorkTally(ctx, &tally), store, cfg, true)
		testutil.FailErr(t, "run maintenance pass", err)
		w := tally.Work()
		passes = pass
		maxPassStatements = max(maxPassStatements, w.Statements)
		maxPassRowsChanged = max(maxPassRowsChanged, w.RowsChanged)
		maxPeakStmtRows = max(maxPeakStmtRows, w.PeakStatementRowsChanged)
		maxPeakTxRows = max(maxPeakTxRows, w.PeakTransactionRowsChanged)
		maxPeakReturned = max(maxPeakReturned, w.PeakStatementRowsReturned)

		if w.PeakStatementRowsChanged > stepLimit || w.PeakTransactionRowsChanged > stepLimit ||
			w.PeakStatementRowsReturned > stepLimit || w.RowsChanged > stepLimit {
			t.Fatalf("pass %d exceeded %d budget: stmts=%d total_changed=%d peak_stmt=%d peak_tx=%d peak_ret=%d",
				pass, stepLimit, w.Statements, w.RowsChanged, w.PeakStatementRowsChanged, w.PeakTransactionRowsChanged, w.PeakStatementRowsReturned)
		}

		if pass == 1 {
			// Fair progress: aged project_removals MUST advance on Pass 1 alongside
			// strictly one bounded deleted-session reclamation batch.
			if got := rep.OperationJournals["project_removals"]; got != DefaultRetentionBatchSize {
				t.Fatalf("pass 1 project_removals purged = %d, want %d", got, DefaultRetentionBatchSize)
			}
			if rep.DeletedSessionReclamations != sessionChatFilesBatch {
				t.Fatalf("pass 1 deleted session reclamations = %d, want %d", rep.DeletedSessionReclamations, sessionChatFilesBatch)
			}
			var pending int
			testutil.FailErr(t, "count pending after pass 1", store.QueryRowContext(ctx, `SELECT count(*) FROM session_delete_reclamations`).Scan(&pending))
			if pending != 1 {
				t.Fatalf("pass 1 drained entire deleted session instead of bounding work: pending=%d", pending)
			}
			t.Logf("pass 1 (journal+chat_files): stmts=%d total_changed=%d peak_stmt=%d peak_tx=%d peak_ret=%d journal=%d reclaim=%d",
				w.Statements, w.RowsChanged, w.PeakStatementRowsChanged, w.PeakTransactionRowsChanged, w.PeakStatementRowsReturned,
				rep.OperationJournals["project_removals"], rep.DeletedSessionReclamations)
		}
		if pass == 4 {
			t.Logf("pass 4 (outside_files cascade): stmts=%d total_changed=%d peak_stmt=%d peak_tx=%d peak_ret=%d reclaim=%d",
				w.Statements, w.RowsChanged, w.PeakStatementRowsChanged, w.PeakTransactionRowsChanged, w.PeakStatementRowsReturned,
				rep.DeletedSessionReclamations)
		}
		if !rep.HasRowProgress() && !rep.IncrementalVacuumed {
			break
		}
	}
	t.Logf("maintenance summary (%d passes): max_stmts=%d max_total_changed=%d max_peak_stmt=%d max_peak_tx=%d max_peak_ret=%d",
		passes, maxPassStatements, maxPassRowsChanged, maxPeakStmtRows, maxPeakTxRows, maxPeakReturned)

	var remainingFiles, remainingJournals, pending int
	testutil.FailErr(t, "count files", store.QueryRowContext(ctx, `SELECT count(*) FROM source_files WHERE project_id = ?`, projectID).Scan(&remainingFiles))
	testutil.FailErr(t, "count journals", store.QueryRowContext(ctx, `SELECT count(*) FROM project_removals WHERE project_id = ?`, projectID).Scan(&remainingJournals))
	testutil.FailErr(t, "count pending", store.QueryRowContext(ctx, `SELECT count(*) FROM session_delete_reclamations`).Scan(&pending))
	if remainingFiles != 0 || remainingJournals != 0 || pending != 0 {
		t.Fatalf("after drain: files=%d journals=%d pending=%d, want 0/0/0", remainingFiles, remainingJournals, pending)
	}
}

func TestDeleteSessionWithoutChatFilesReclaimsOrphanedOutsideFileOnRestart(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "store.db")
	store, err := Open(storePath)
	testutil.FailErr(t, "open store", err)
	ctx := t.Context()
	const (
		projectID     = "proj-empty-sess-reclaim"
		ownerSess     = "sess-owner-live"
		unrelatedSess = "sess-zero-chat-files"
	)
	testdbseed.InsertProject(t, store, projectID)
	outsideRootID, err := New(store).GetProjectOutsideRootID(ctx, projectID)
	testutil.FailErr(t, "get outside root", err)
	testdbseed.InsertSession(t, store, ownerSess, projectID)
	testdbseed.InsertSession(t, store, unrelatedSess, projectID)

	files := seedOutsideSessionFiles(t, store, projectID, outsideRootID, ownerSess, 2, "zero")
	orphanFile, keptFile := files[0], files[1]
	// Leave orphanFile unreferenced while keptFile remains referenced by ownerSess.
	_, err = store.ExecContext(ctx, `DELETE FROM source_chat_files WHERE file_id = ?`, orphanFile)
	testutil.FailErr(t, "orphan outside file", err)

	// Commit logical delete for unrelatedSess (which has ZERO source_chat_files rows)
	// and close + reopen the same path to simulate a real restart before
	// foreground reclamation runs.
	tx, err := store.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin delete tx", err)
	removed, gotProject, err := DeleteSessionTreeOnly(ctx, tx, unrelatedSess)
	testutil.FailErr(t, "delete session tree only", err)
	testutil.FailErr(t, "commit delete tx", tx.Commit())
	if len(removed) != 1 || gotProject != projectID {
		t.Fatalf("removed=%v project=%q, want [%s] %q", removed, gotProject, unrelatedSess, projectID)
	}

	var pendingBefore int
	testutil.FailErr(t, "count pending before restart", store.QueryRowContext(ctx,
		`SELECT count(*) FROM session_delete_reclamations WHERE session_id = ?`, unrelatedSess).Scan(&pendingBefore))
	if pendingBefore != 1 {
		t.Fatalf("pending reclamation for zero-chat-file session = %d, want 1", pendingBefore)
	}
	testutil.FailErr(t, "close store before simulated restart", store.Close())

	reopened, err := Open(storePath)
	testutil.FailErr(t, "reopen store after simulated restart", err)
	t.Cleanup(func() { _ = reopened.Close() })
	if auditPending, err := reopened.IntegrityAuditPending(ctx); err != nil {
		testutil.FailErr(t, "check integrity audit after reopen", err)
	} else if auditPending {
		testutil.FailErr(t, "complete integrity audit after reopen", AuditIntegrity(ctx, reopened))
	}

	var pendingAfterReopen int
	testutil.FailErr(t, "count pending after reopen", reopened.QueryRowContext(ctx,
		`SELECT count(*) FROM session_delete_reclamations WHERE session_id = ?`, unrelatedSess).Scan(&pendingAfterReopen))
	if pendingAfterReopen != 1 {
		t.Fatalf("pending reclamation lost across reopen: got %d, want 1", pendingAfterReopen)
	}

	cfg := DefaultRetention()
	cfg.Enabled = true
	progressedPasses := 0
	for range 10 {
		rep, err := RunMaintenancePass(ctx, reopened, cfg, true)
		testutil.FailErr(t, "maintenance pass", err)
		if rep.TotalDeleted() == 0 && !rep.IncrementalVacuumed {
			break
		}
		progressedPasses++
	}
	if progressedPasses == 0 {
		t.Fatal("maintenance reported no row progress for pending outside reclamation after reopen")
	}

	var orphanCount, keptCount, pendingAfter int
	testutil.FailErr(t, "count orphan", reopened.QueryRowContext(ctx, `SELECT count(*) FROM source_files WHERE id = ?`, orphanFile).Scan(&orphanCount))
	testutil.FailErr(t, "count kept", reopened.QueryRowContext(ctx, `SELECT count(*) FROM source_files WHERE id = ?`, keptFile).Scan(&keptCount))
	testutil.FailErr(t, "count pending after", reopened.QueryRowContext(ctx, `SELECT count(*) FROM session_delete_reclamations WHERE project_id = ?`, projectID).Scan(&pendingAfter))
	if orphanCount != 0 || keptCount != 1 || pendingAfter != 0 {
		t.Fatalf("after restart recovery: orphan=%d kept=%d pending=%d, want 0/1/0", orphanCount, keptCount, pendingAfter)
	}
}

func TestDeleteSessionTreeBatchedBoundsWorkOnSingleOutsideFileWithManyVersions(t *testing.T) {
	store := openTestDB(t)
	ctx := t.Context()
	const (
		projectID    = "proj-outside-many-versions"
		delSess      = "sess-outside-many-versions"
		now          = "2026-12-06T00:00:00Z"
		stepLimit    = 16_384
		versionCount = 6000
	)
	testdbseed.InsertProject(t, store, projectID)
	outsideRootID, err := New(store).GetProjectOutsideRootID(ctx, projectID)
	testutil.FailErr(t, "get outside root", err)
	testdbseed.InsertSession(t, store, delSess, projectID)

	const (
		dirID  = "mv-dir"
		fileID = "mv-file-00001"
		name   = "mv-file.txt"
	)
	_, err = store.ExecContext(ctx, `
		INSERT OR IGNORE INTO source_directories (id, project_id, root_id, parent_id, name, present, ordinal, observed_ts)
		VALUES (?, ?, ?, NULL, '', 1, 0, ?)`, dirID, projectID, outsideRootID, now)
	testutil.FailErr(t, "insert outside dir", err)

	tx, err := store.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin seed tx", err)
	defer func() { _ = tx.Rollback() }()

	_, err = tx.ExecContext(ctx, `
		INSERT INTO source_files (id, project_id, entry_kind, created_ts)
		VALUES (?, ?, 'file', ?)`, fileID, projectID, now)
	testutil.FailErr(t, "insert source file", err)

	var prevVerID, lastEffID string
	for i := range versionCount {
		opID := fmt.Sprintf("mv-op-%05d", i)
		verID := fmt.Sprintf("mv-ver-%05d", i)
		effID := fmt.Sprintf("mv-eff-%05d", i)
		_, err := tx.ExecContext(ctx, `
			INSERT INTO source_operations (id, project_id, origin, cause, session_id, capture_quality, started_ts, committed_ts)
			VALUES (?, ?, 'agent', 'seed', ?, 'exact', ?, ?)`, opID, projectID, delSess, now, now)
		testutil.FailErr(t, "insert op", err)

		var parentArg any
		if prevVerID != "" {
			parentArg = prevVerID
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO source_versions (id, file_id, project_id, parent_version_id, operation_id, root_id, path, state, content_sha256, byte_size, capture_state, capture_quality, created_ts, seq)
			VALUES (?, ?, ?, ?, ?, ?, ?, 'content', ?, 4, 'metadata_only', 'exact', ?, ?)`,
			verID, fileID, projectID, parentArg, opID, outsideRootID, name, fmt.Sprintf("%064x", i+1), now, i+1)
		testutil.FailErr(t, "insert version", err)

		_, err = tx.ExecContext(ctx, `
			INSERT INTO source_effects (id, project_id, operation_id, file_id, before_version_id, after_version_id, root_id, path, op, entry_kind, ordinal, created_ts)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'write', 'file', ?, ?)`,
			effID, projectID, opID, fileID, parentArg, verID, outsideRootID, name, i+1, now)
		testutil.FailErr(t, "insert effect", err)
		prevVerID = verID
		lastEffID = effID
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO source_head_entries (project_id, branch_id, file_id, version_id, root_id, directory_id, name, state, content_sha256, ordinal, observed_ts)
		VALUES (?, '', ?, ?, ?, ?, ?, 'content', ?, 1, ?)`,
		projectID, fileID, prevVerID, outsideRootID, dirID, name, fmt.Sprintf("%064x", versionCount), now)
	testutil.FailErr(t, "insert head entry", err)
	_, err = tx.ExecContext(ctx, `
		INSERT INTO source_presentation_watermarks (project_id, file_id, seen_after_ordinal, through_ordinal, displayed_effect_id, seen_ts)
		VALUES (?, ?, 0, ?, ?, ?)`,
		projectID, fileID, versionCount, lastEffID, now)
	testutil.FailErr(t, "insert presentation watermark on last effect", err)
	_, err = tx.ExecContext(ctx, `
		INSERT INTO source_chat_files (session_id, file_id, changed, read, opened, first_ts, last_ts)
		VALUES (?, ?, 1, 0, 0, ?, ?)`, delSess, fileID, now, now)
	testutil.FailErr(t, "insert chat file", err)

	// Seed a second small outside file ordered after the large file so a wedged
	// drain on the large file would also strand this file behind it.
	const (
		smallFileID = "mv-file-00002"
		smallOpID   = "mv-small-op"
		smallVerID  = "mv-small-ver"
		smallEffID  = "mv-small-eff"
		smallName   = "mv-small.txt"
	)
	_, err = tx.ExecContext(ctx, `
		INSERT INTO source_operations (id, project_id, origin, cause, session_id, capture_quality, started_ts, committed_ts)
		VALUES (?, ?, 'agent', 'seed', ?, 'exact', ?, ?)`, smallOpID, projectID, delSess, now, now)
	testutil.FailErr(t, "insert small op", err)
	_, err = tx.ExecContext(ctx, `
		INSERT INTO source_files (id, project_id, entry_kind, created_ts)
		VALUES (?, ?, 'file', ?)`, smallFileID, projectID, now)
	testutil.FailErr(t, "insert small file", err)
	_, err = tx.ExecContext(ctx, `
		INSERT INTO source_versions (id, file_id, project_id, operation_id, root_id, path, state, content_sha256, byte_size, capture_state, capture_quality, created_ts, seq)
		VALUES (?, ?, ?, ?, ?, ?, 'content', ?, 4, 'metadata_only', 'exact', ?, ?)`,
		smallVerID, smallFileID, projectID, smallOpID, outsideRootID, smallName, fmt.Sprintf("%064x", versionCount+1), now, versionCount+1)
	testutil.FailErr(t, "insert small version", err)
	_, err = tx.ExecContext(ctx, `
		INSERT INTO source_effects (id, project_id, operation_id, file_id, after_version_id, root_id, path, op, entry_kind, ordinal, created_ts)
		VALUES (?, ?, ?, ?, ?, ?, ?, 'create', 'file', ?, ?)`,
		smallEffID, projectID, smallOpID, smallFileID, smallVerID, outsideRootID, smallName, versionCount+1, now)
	testutil.FailErr(t, "insert small effect", err)
	_, err = tx.ExecContext(ctx, `
		INSERT INTO source_head_entries (project_id, branch_id, file_id, version_id, root_id, directory_id, name, state, content_sha256, ordinal, observed_ts)
		VALUES (?, '', ?, ?, ?, ?, ?, 'content', ?, 2, ?)`,
		projectID, smallFileID, smallVerID, outsideRootID, dirID, smallName, fmt.Sprintf("%064x", versionCount+1), now)
	testutil.FailErr(t, "insert small head entry", err)
	_, err = tx.ExecContext(ctx, `
		INSERT INTO source_chat_files (session_id, file_id, changed, read, opened, first_ts, last_ts)
		VALUES (?, ?, 1, 0, 0, ?, ?)`, delSess, smallFileID, now, now)
	testutil.FailErr(t, "insert small chat file", err)
	testutil.FailErr(t, "commit seed tx", tx.Commit())

	var tally WorkTally
	wctx := WithWorkTally(ctx, &tally)

	tx, err = store.BeginTx(wctx, nil)
	testutil.FailErr(t, "begin delete tx", err)
	_, gotProject, err := DeleteSessionTreeOnly(wctx, tx, delSess)
	testutil.FailErr(t, "delete session tree only", err)
	testutil.FailErr(t, "commit delete tx", tx.Commit())

	testutil.FailErr(t, "reclaim deleted session", ReclaimDeletedSessionsForProject(wctx, store, gotProject))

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

	var remFiles, remVers, remEffs, remOps, remWatermarks int
	testutil.FailErr(t, "count files", store.QueryRowContext(ctx, `SELECT count(*) FROM source_files WHERE project_id = ?`, projectID).Scan(&remFiles))
	testutil.FailErr(t, "count versions", store.QueryRowContext(ctx, `SELECT count(*) FROM source_versions WHERE project_id = ?`, projectID).Scan(&remVers))
	testutil.FailErr(t, "count effects", store.QueryRowContext(ctx, `SELECT count(*) FROM source_effects WHERE project_id = ?`, projectID).Scan(&remEffs))
	testutil.FailErr(t, "count ops", store.QueryRowContext(ctx, `SELECT count(*) FROM source_operations WHERE project_id = ?`, projectID).Scan(&remOps))
	testutil.FailErr(t, "count watermarks", store.QueryRowContext(ctx, `SELECT count(*) FROM source_presentation_watermarks WHERE project_id = ?`, projectID).Scan(&remWatermarks))
	if remFiles != 0 || remVers != 0 || remEffs != 0 || remOps != 0 || remWatermarks != 0 {
		t.Fatalf("remaining files=%d versions=%d effects=%d ops=%d watermarks=%d, want 0/0/0/0/0", remFiles, remVers, remEffs, remOps, remWatermarks)
	}
}

func TestReclaimDeletedSessionsStepCountsOnlyDeletedFiles(t *testing.T) {
	store := openTestDB(t)
	ctx := t.Context()
	const projectID = "proj-reclaim-count"
	testdbseed.InsertProject(t, store, projectID)
	outsideRootID, err := New(store).GetProjectOutsideRootID(ctx, projectID)
	testutil.FailErr(t, "get outside root", err)

	// 1. Deleted session with zero chat files and zero unreferenced outside files.
	testdbseed.InsertSession(t, store, "sess-empty", projectID)
	tx, err := store.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin empty delete", err)
	_, _, err = DeleteSessionTreeOnly(ctx, tx, "sess-empty")
	testutil.FailErr(t, "delete empty session", err)
	testutil.FailErr(t, "commit empty delete", tx.Commit())

	reclaimed, progressed, err := reclaimDeletedSessionsStep(ctx, store)
	testutil.FailErr(t, "reclaim empty step", err)
	if reclaimed != 0 || !progressed {
		t.Fatalf("reclaim empty step = (%d, %v), want (0, true)", reclaimed, progressed)
	}
	var pending int
	testutil.FailErr(t, "count pending after empty", store.QueryRowContext(ctx, `SELECT count(*) FROM session_delete_reclamations`).Scan(&pending))
	if pending != 0 {
		t.Fatalf("pending reclamations = %d, want 0", pending)
	}

	// 2. Deleted session with 3 unreferenced outside files returns 3, then 0 on marker cleanup.
	testdbseed.InsertSession(t, store, "sess-three", projectID)
	files := seedOutsideSessionFiles(t, store, projectID, outsideRootID, "sess-three", 3, "cnt")
	_, err = store.ExecContext(ctx, `DELETE FROM source_chat_files WHERE session_id = 'sess-three'`)
	testutil.FailErr(t, "detach chat files", err)
	tx, err = store.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin three delete", err)
	_, _, err = DeleteSessionTreeOnly(ctx, tx, "sess-three")
	testutil.FailErr(t, "delete three session", err)
	testutil.FailErr(t, "commit three delete", tx.Commit())

	reclaimed, progressed, err = reclaimDeletedSessionsStep(ctx, store)
	testutil.FailErr(t, "reclaim outside files step", err)
	if reclaimed != int64(len(files)) || !progressed {
		t.Fatalf("reclaim outside files step = (%d, %v), want (%d, true)", reclaimed, progressed, len(files))
	}
	reclaimed, progressed, err = reclaimDeletedSessionsStep(ctx, store)
	testutil.FailErr(t, "complete marker step", err)
	if reclaimed != 0 || !progressed {
		t.Fatalf("complete marker step = (%d, %v), want (0, true)", reclaimed, progressed)
	}
}

func TestDrainMaintenanceCompletesEmptyAndLargeDeletedSessionsInOneWake(t *testing.T) {
	store := openTestDB(t)
	ctx := t.Context()
	const (
		projectID    = "proj-drain-reclaim"
		now          = "2026-12-06T00:00:00Z"
		versionCount = outsideFileRowBudget + 100
		dirID        = "drain-outside-dir"
		largeFileID  = "drain-large-file"
	)
	testdbseed.InsertProject(t, store, projectID)
	outsideRootID, err := New(store).GetProjectOutsideRootID(ctx, projectID)
	testutil.FailErr(t, "get outside root", err)

	// Three deleted sessions:
	// 1) sess-01-empty: zero files, ordered first so removing its marker yields 0 deleted files.
	// 2) sess-02-large: one large outside file (> outsideFileRowBudget) whose initial drain chunks delete 0 files.
	// 3) sess-03-small: two small outside files waiting behind the first two sessions.
	for _, id := range []string{"sess-01-empty", "sess-02-large", "sess-03-small"} {
		testdbseed.InsertSession(t, store, id, projectID)
	}

	// Seed the large outside file (> outsideFileRowBudget rows) unreferenced by live chats.
	_, err = store.ExecContext(ctx, `
		INSERT OR IGNORE INTO source_directories (id, project_id, root_id, parent_id, name, present, ordinal, observed_ts)
		VALUES (?, ?, ?, NULL, '', 1, 0, ?)`, dirID, projectID, outsideRootID, now)
	testutil.FailErr(t, "insert outside dir", err)
	tx, err := store.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin large file seed", err)
	_, err = tx.ExecContext(ctx, `INSERT INTO source_files (id, project_id, entry_kind, created_ts) VALUES (?, ?, 'file', ?)`,
		largeFileID, projectID, now)
	testutil.FailErr(t, "insert large file", err)
	var prevVerID string
	for i := range versionCount {
		opID := fmt.Sprintf("drain-op-%05d", i)
		verID := fmt.Sprintf("drain-ver-%05d", i)
		effID := fmt.Sprintf("drain-eff-%05d", i)
		_, err := tx.ExecContext(ctx, `
			INSERT INTO source_operations (id, project_id, origin, cause, session_id, capture_quality, started_ts, committed_ts)
			VALUES (?, ?, 'agent', 'seed', 'sess-02-large', 'exact', ?, ?)`, opID, projectID, now, now)
		testutil.FailErr(t, "insert op", err)
		var parentArg any
		if prevVerID != "" {
			parentArg = prevVerID
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO source_versions (id, file_id, project_id, parent_version_id, operation_id, root_id, path, state, content_sha256, byte_size, capture_state, capture_quality, created_ts, seq)
			VALUES (?, ?, ?, ?, ?, ?, 'large.txt', 'content', ?, 4, 'metadata_only', 'exact', ?, ?)`,
			verID, largeFileID, projectID, parentArg, opID, outsideRootID, fmt.Sprintf("%064x", i+1), now, i+1)
		testutil.FailErr(t, "insert version", err)
		_, err = tx.ExecContext(ctx, `
			INSERT INTO source_effects (id, project_id, operation_id, file_id, before_version_id, after_version_id, root_id, path, op, entry_kind, ordinal, created_ts)
			VALUES (?, ?, ?, ?, ?, ?, ?, 'large.txt', 'write', 'file', ?, ?)`,
			effID, projectID, opID, largeFileID, parentArg, verID, outsideRootID, i+1, now)
		testutil.FailErr(t, "insert effect", err)
		prevVerID = verID
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO source_head_entries (project_id, branch_id, file_id, version_id, root_id, directory_id, name, state, content_sha256, ordinal, observed_ts)
		VALUES (?, '', ?, ?, ?, ?, 'large.txt', 'content', ?, 1, ?)`,
		projectID, largeFileID, prevVerID, outsideRootID, dirID, fmt.Sprintf("%064x", versionCount), now)
	testutil.FailErr(t, "insert large head entry", err)
	testutil.FailErr(t, "commit large file seed", tx.Commit())

	// Seed 2 small outside files and detach their chat links so Step 2 reclaims all 3 outside files.
	smallFiles := seedOutsideSessionFiles(t, store, projectID, outsideRootID, "sess-03-small", 2, "drsmall")
	_, err = store.ExecContext(ctx, `DELETE FROM source_chat_files WHERE session_id = 'sess-03-small'`)
	testutil.FailErr(t, "detach small chat files", err)

	for _, id := range []string{"sess-01-empty", "sess-02-large", "sess-03-small"} {
		tx, err := store.BeginTx(ctx, nil)
		testutil.FailErr(t, "begin delete "+id, err)
		_, _, err = DeleteSessionTreeOnly(ctx, tx, id)
		testutil.FailErr(t, "delete "+id, err)
		testutil.FailErr(t, "commit delete "+id, tx.Commit())
	}

	cfg := DefaultRetention()
	cfg.Enabled = true
	cfg.IncrementalVacuumMinFreelistPages = 0
	testutil.FailErr(t, "drain one wake", drainMaintenance(ctx, store, cfg, func(context.Context, *Store) error { return nil }))

	var pending, remFiles int
	testutil.FailErr(t, "count pending", store.QueryRowContext(ctx, `SELECT count(*) FROM session_delete_reclamations`).Scan(&pending))
	testutil.FailErr(t, "count files", store.QueryRowContext(ctx, `SELECT count(*) FROM source_files WHERE project_id = ?`, projectID).Scan(&remFiles))
	if pending != 0 || remFiles != 0 {
		t.Fatalf("after one wake: pending=%d remaining_files=%d, want 0/0", pending, remFiles)
	}
	wantDeleted := int64(1 + len(smallFiles))
	if got := store.maintenanceState.counters.rowsDeleted; got != wantDeleted {
		t.Fatalf("reported rowsDeleted = %d, want %d (exact deleted files)", got, wantDeleted)
	}
}
