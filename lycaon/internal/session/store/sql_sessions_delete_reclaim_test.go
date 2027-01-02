package store

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func seedStoreOutsideFile(t *testing.T, database db.ReadHandle, projectID, outsideRootID, sessionID, suffix string) string {
	t.Helper()
	const now = "2026-12-06T00:00:00Z"
	dirID := "dir-outside-root"
	fileID := "file-" + suffix
	verID := "ver-" + suffix
	effID := "eff-" + suffix
	opID := "op-" + suffix
	name := suffix + ".txt"
	_, err := database.ExecContext(t.Context(), `
		INSERT OR IGNORE INTO source_directories (id, project_id, root_id, parent_id, name, present, ordinal, observed_ts)
		VALUES (?, ?, ?, NULL, '', 1, 0, ?)`, dirID, projectID, outsideRootID, now)
	testutil.FailErr(t, "insert dir", err)
	_, err = database.ExecContext(t.Context(), `
		INSERT OR IGNORE INTO source_operations (id, project_id, origin, cause, session_id, capture_quality, started_ts, committed_ts)
		VALUES (?, ?, 'agent', 'test', ?, 'exact', ?, ?)`, opID, projectID, sessionID, now, now)
	testutil.FailErr(t, "insert op", err)
	_, err = database.ExecContext(t.Context(), `
		INSERT INTO source_files (id, project_id, entry_kind, created_ts)
		VALUES (?, ?, 'file', ?)`, fileID, projectID, now)
	testutil.FailErr(t, "insert file", err)
	_, err = database.ExecContext(t.Context(), `
		INSERT INTO source_versions (id, file_id, project_id, operation_id, root_id, path, state, content_sha256, byte_size, capture_state, capture_quality, created_ts, seq)
		VALUES (?, ?, ?, ?, ?, ?, 'content', ?, 4, 'metadata_only', 'exact', ?, (SELECT COALESCE(MAX(seq),0)+1 FROM source_versions WHERE project_id = ?))`,
		verID, fileID, projectID, opID, outsideRootID, name, fmt.Sprintf("%064x", len(suffix)+1), now, projectID)
	testutil.FailErr(t, "insert version", err)
	_, err = database.ExecContext(t.Context(), `
		INSERT INTO source_effects (id, project_id, operation_id, file_id, after_version_id, root_id, path, op, entry_kind, ordinal, created_ts)
		VALUES (?, ?, ?, ?, ?, ?, ?, 'create', 'file', (SELECT COALESCE(MAX(ordinal),0)+1 FROM source_effects WHERE project_id = ?), ?)`,
		effID, projectID, opID, fileID, verID, outsideRootID, name, projectID, now)
	testutil.FailErr(t, "insert effect", err)
	_, err = database.ExecContext(t.Context(), `
		INSERT INTO source_head_entries (project_id, branch_id, file_id, version_id, root_id, directory_id, name, state, content_sha256, ordinal, observed_ts)
		VALUES (?, '', ?, ?, ?, ?, ?, 'content', ?, (SELECT COALESCE(MAX(ordinal),0)+1 FROM source_head_entries WHERE project_id = ?), ?)`,
		projectID, fileID, verID, outsideRootID, dirID, name, fmt.Sprintf("%064x", len(suffix)+1), projectID, now)
	testutil.FailErr(t, "insert head", err)
	_, err = database.ExecContext(t.Context(), `
		INSERT INTO source_chat_files (session_id, file_id, changed, read, opened, first_ts, last_ts)
		VALUES (?, ?, 1, 0, 0, ?, ?)`, sessionID, fileID, now, now)
	testutil.FailErr(t, "insert chat file", err)
	return fileID
}

func TestSessionDeletePreCommitFailureLeavesLiveSessionAndChatFilesIntact(t *testing.T) {
	repository := newSQLTestStore(t)
	ctx := t.Context()
	repository.SetEventOutbox(eventoutbox.New(repository.core.db, events.NewMemoryHub()), &events.Publisher{})

	sess, err := repository.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	outsideRootID, err := db.New(repository.core.db).GetProjectOutsideRootID(ctx, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "get outside root", err)
	seedStoreOutsideFile(t, repository.core.db, testdbseed.DefaultProjectID, outsideRootID, sess.ID, "precommit-a")

	// Cancelled context before commit must leave session and source_chat_files untouched.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := repository.Sessions.Delete(canceled, sess.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("delete with canceled ctx = %v, want context.Canceled", err)
	}

	// Failure inside the logical delete tx (e.g. outbox insert failure) must roll back everything.
	_, err = repository.core.db.ExecContext(ctx, `CREATE TRIGGER reject_delete_outbox BEFORE INSERT ON event_outbox BEGIN SELECT RAISE(ABORT, 'outbox rejected'); END`)
	testutil.FailErr(t, "install outbox failure trigger", err)
	if err := repository.Sessions.Delete(ctx, sess.ID); err == nil {
		t.Fatal("expected delete to fail when outbox insert fails")
	}
	_, err = repository.core.db.ExecContext(ctx, `DROP TRIGGER reject_delete_outbox`)
	testutil.FailErr(t, "drop outbox failure trigger", err)

	if _, err := repository.Sessions.Get(ctx, sess.ID); err != nil {
		t.Fatalf("live session disappeared after failed delete: %v", err)
	}
	var refs, files int
	testutil.FailErr(t, "count chat refs", repository.core.db.QueryRowContext(ctx, `SELECT count(*) FROM source_chat_files WHERE session_id = ?`, sess.ID).Scan(&refs))
	testutil.FailErr(t, "count outside files", repository.core.db.QueryRowContext(ctx, `SELECT count(*) FROM source_files WHERE project_id = ?`, testdbseed.DefaultProjectID).Scan(&files))
	if refs != 1 || files != 1 {
		t.Fatalf("failed delete mutated live session refs=%d files=%d, want 1/1", refs, files)
	}
}

func TestSessionDeleteAtomicWithDescendantsSharedFilesAndPostCommitRecovery(t *testing.T) {
	repository := newSQLTestStore(t)
	ctx := t.Context()
	outbox := eventoutbox.New(repository.core.db, events.NewMemoryHub())
	repository.SetEventOutbox(outbox, &events.Publisher{})

	parent, err := repository.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	child, err := repository.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "implementer", Prompt: "work"})
	testutil.FailErr(t, "create child", err)
	sibling, err := repository.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create sibling", err)

	outsideRootID, err := db.New(repository.core.db).GetProjectOutsideRootID(ctx, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "get outside root", err)
	exclusiveFile := seedStoreOutsideFile(t, repository.core.db, testdbseed.DefaultProjectID, outsideRootID, parent.ID, "exclusive")
	sharedFile := seedStoreOutsideFile(t, repository.core.db, testdbseed.DefaultProjectID, outsideRootID, parent.ID, "shared")
	_, err = repository.core.db.ExecContext(ctx, `
		INSERT INTO source_chat_files (session_id, file_id, changed, read, opened, first_ts, last_ts)
		VALUES (?, ?, 0, 1, 0, '2026-12-06T00:00:00Z', '2026-12-06T00:00:00Z')`, sibling.ID, sharedFile)
	testutil.FailErr(t, "share file with sibling", err)

	// Force post-commit physical reclamation to fail while logical delete tx commits cleanly.
	_, err = repository.core.db.ExecContext(ctx, `CREATE TRIGGER reject_reclaim_delete BEFORE DELETE ON source_chat_files BEGIN SELECT RAISE(ABORT, 'simulated post-commit reclaim failure'); END`)
	testutil.FailErr(t, "install post-commit reclaim failure trigger", err)

	// Delete must still succeed because logical delete + outbox events committed atomically
	// and post-commit invalidation/outbox.Notify ran before deferred physical reclamation.
	testutil.FailErr(t, "delete parent tree", repository.Sessions.Delete(ctx, parent.ID))

	// Both parent and descendant are immediately NotFound, and retrying Delete returns ErrSessionNotFound.
	if _, err := repository.Sessions.Get(ctx, parent.ID); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("get deleted parent = %v, want ErrSessionNotFound", err)
	}
	if _, err := repository.Sessions.Get(ctx, child.ID); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("get deleted child = %v, want ErrSessionNotFound", err)
	}
	if err := repository.Sessions.Delete(ctx, parent.ID); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("retry delete = %v, want ErrSessionNotFound", err)
	}

	// The commit leaves exactly one delete event for the parent and one for the descendant.
	for _, id := range []string{parent.ID, child.ID} {
		var deleteEvents int
		testutil.FailErr(t, "count committed delete events", repository.core.db.QueryRowContext(ctx, `
			SELECT count(*) FROM event_outbox
			WHERE session_id = ? AND data_json LIKE '%"deleted"%'`, id).Scan(&deleteEvents))
		if deleteEvents != 1 {
			t.Fatalf("committed delete events for %s = %d, want 1", id, deleteEvents)
		}
	}

	// Drop the simulated post-commit fault and verify recovery completes via maintenance
	// without retrying Delete, retaining the shared file and removing the exclusive file.
	_, err = repository.core.db.ExecContext(ctx, `DROP TRIGGER reject_reclaim_delete`)
	testutil.FailErr(t, "drop post-commit reclaim failure trigger", err)
	for range 10 {
		report, err := db.RunMaintenancePass(ctx, repository.core.db, db.RetentionConfig{Enabled: true}, true)
		testutil.FailErr(t, "resume reclamation via maintenance pass", err)
		if !report.HasRowProgress() {
			break
		}
	}

	var exclusiveCount, sharedCount, pending int
	testutil.FailErr(t, "count exclusive file", repository.core.db.QueryRowContext(ctx, `SELECT count(*) FROM source_files WHERE id = ?`, exclusiveFile).Scan(&exclusiveCount))
	testutil.FailErr(t, "count shared file", repository.core.db.QueryRowContext(ctx, `SELECT count(*) FROM source_files WHERE id = ?`, sharedFile).Scan(&sharedCount))
	testutil.FailErr(t, "count pending reclamations", repository.core.db.QueryRowContext(ctx, `SELECT count(*) FROM session_delete_reclamations`).Scan(&pending))
	if exclusiveCount != 0 || sharedCount != 1 || pending != 0 {
		t.Fatalf("after recovery: exclusive=%d shared=%d pending=%d, want 0/1/0", exclusiveCount, sharedCount, pending)
	}
}

func TestSessionDeleteWithoutChatFilesReclaimsOrphanedOutsideFileAndKeepsReferenced(t *testing.T) {
	repository := newSQLTestStore(t)
	ctx := t.Context()
	repository.SetEventOutbox(eventoutbox.New(repository.core.db, events.NewMemoryHub()), &events.Publisher{})

	ownerSess, err := repository.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create owner session", err)
	unrelatedSess, err := repository.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create unrelated session", err)

	outsideRootID, err := db.New(repository.core.db).GetProjectOutsideRootID(ctx, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "get outside root", err)
	orphanFile := seedStoreOutsideFile(t, repository.core.db, testdbseed.DefaultProjectID, outsideRootID, ownerSess.ID, "orphan")
	keptFile := seedStoreOutsideFile(t, repository.core.db, testdbseed.DefaultProjectID, outsideRootID, ownerSess.ID, "kept")

	// Leave orphanFile unreferenced while keptFile remains referenced by ownerSess.
	_, err = repository.core.db.ExecContext(ctx, `DELETE FROM source_chat_files WHERE file_id = ?`, orphanFile)
	testutil.FailErr(t, "orphan outside file", err)

	// Deleting unrelatedSess (zero source_chat_files rows) must still reclaim orphanFile
	// and preserve keptFile.
	testutil.FailErr(t, "delete unrelated session without chat files", repository.Sessions.Delete(ctx, unrelatedSess.ID))

	var orphanCount, keptCount, pending int
	testutil.FailErr(t, "count orphan", repository.core.db.QueryRowContext(ctx, `SELECT count(*) FROM source_files WHERE id = ?`, orphanFile).Scan(&orphanCount))
	testutil.FailErr(t, "count kept", repository.core.db.QueryRowContext(ctx, `SELECT count(*) FROM source_files WHERE id = ?`, keptFile).Scan(&keptCount))
	testutil.FailErr(t, "count pending", repository.core.db.QueryRowContext(ctx, `SELECT count(*) FROM session_delete_reclamations WHERE project_id = ?`, testdbseed.DefaultProjectID).Scan(&pending))
	if orphanCount != 0 || keptCount != 1 || pending != 0 {
		t.Fatalf("after foreground delete: orphan=%d kept=%d pending=%d, want 0/1/0", orphanCount, keptCount, pending)
	}
}
