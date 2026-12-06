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

	treeIDs, err := SessionTreeIDs(wctx, store, delSess)
	testutil.FailErr(t, "list session tree", err)
	testutil.FailErr(t, "drain session chat files", DeleteSessionChatFilesBatched(wctx, store, treeIDs))

	tx, err := store.BeginTx(wctx, nil)
	testutil.FailErr(t, "begin session delete tx", err)
	removed, gotProject, err := DeleteSessionTreeOnly(wctx, tx, delSess)
	testutil.FailErr(t, "delete session tree only", err)
	testutil.FailErr(t, "commit session delete tx", tx.Commit())
	if len(removed) != 1 || gotProject != projectID {
		t.Fatalf("removed=%v project=%q, want [%s] %q", removed, gotProject, delSess, projectID)
	}
	testutil.FailErr(t, "release outside files batched", ReleaseOutsideFilesBatched(wctx, store, gotProject))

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

	var remainingFiles, remainingChatFiles int
	testutil.FailErr(t, "count remaining files", store.QueryRowContext(ctx, `SELECT count(*) FROM source_files WHERE project_id = ?`, projectID).Scan(&remainingFiles))
	testutil.FailErr(t, "count remaining deleted-session chat files", store.QueryRowContext(ctx, `SELECT count(*) FROM source_chat_files WHERE session_id = ?`, delSess).Scan(&remainingChatFiles))
	if remainingFiles != sharedCount {
		t.Fatalf("remaining outside source_files = %d, want %d shared files", remainingFiles, sharedCount)
	}
	if remainingChatFiles != 0 {
		t.Fatalf("remaining source_chat_files for deleted session = %d, want 0", remainingChatFiles)
	}
}

func TestDeleteSessionOutsideFilesCrashRecoveryResumesCleanly(t *testing.T) {
	store := openTestDB(t)
	ctx := t.Context()
	const (
		projectID = "proj-outside-recover"
		sessID    = "sess-outside-recover"
	)
	testdbseed.InsertProject(t, store, projectID)
	outsideRootID, err := New(store).GetProjectOutsideRootID(ctx, projectID)
	testutil.FailErr(t, "get outside root", err)
	testdbseed.InsertSession(t, store, sessID, projectID)
	seedOutsideSessionFiles(t, store, projectID, outsideRootID, sessID, outsideFileReleaseBatch+50, "rec")

	// Simulate crash after draining source_chat_files, before deleting session:
	// source_files must remain intact until session delete commits.
	testutil.FailErr(t, "drain chat files before crash", DeleteSessionChatFilesBatched(ctx, store, []string{sessID}))
	var filesBeforeDelete int
	testutil.FailErr(t, "count files before session delete", store.QueryRowContext(ctx, `SELECT count(*) FROM source_files WHERE project_id = ?`, projectID).Scan(&filesBeforeDelete))
	if filesBeforeDelete != outsideFileReleaseBatch+50 {
		t.Fatalf("files before session delete = %d, want %d", filesBeforeDelete, outsideFileReleaseBatch+50)
	}

	// Resume: delete session durably, then simulate crash before outside-file release.
	tx, err := store.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin resume delete tx", err)
	_, _, err = DeleteSessionTreeOnly(ctx, tx, sessID)
	testutil.FailErr(t, "delete session tree only", err)
	testutil.FailErr(t, "commit resume delete tx", tx.Commit())

	// Resume outside-file release and verify idempotency on repeat.
	testutil.FailErr(t, "release outside files after crash", ReleaseOutsideFilesBatched(ctx, store, projectID))
	testutil.FailErr(t, "repeat release outside files", ReleaseOutsideFilesBatched(ctx, store, projectID))

	var filesAfter, opsAfter int
	testutil.FailErr(t, "count files after recovery", store.QueryRowContext(ctx, `SELECT count(*) FROM source_files WHERE project_id = ?`, projectID).Scan(&filesAfter))
	testutil.FailErr(t, "count orphan ops after recovery", store.QueryRowContext(ctx, `SELECT count(*) FROM source_operations WHERE project_id = ?`, projectID).Scan(&opsAfter))
	if filesAfter != 0 || opsAfter != 0 {
		t.Fatalf("after recovery: files=%d ops=%d, want 0/0", filesAfter, opsAfter)
	}
}
