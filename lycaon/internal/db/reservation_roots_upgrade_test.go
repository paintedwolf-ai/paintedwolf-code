package db

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestReservationUpgradePreservesFileIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	source := releasedRevision4Store(t, path)
	seedEvidenceRootFixture(t, source)
	_, err := source.ExecContext(t.Context(), `INSERT INTO call_reservations(path,agent,session_id,created_at) VALUES
 (' file ','a','sess-pinned','2026-01-01T00:00:00Z'),
 ('@main/ file ','a','sess-pinned','2026-01-01T00:00:00Z'),
 ('@FEATURE/ file ','a','sess-pinned','2026-01-01T00:00:00Z'),
 ('file','b','sess-default','2026-01-01T00:00:00Z')`)
	testutil.FailErr(t, "seed holds", err)
	// Only the holds of jobs that work or wait to land are kept.
	for id, state := range map[string][2]any{"works": {"running", nil}, "waits": {"failed", "pending"}, "gone": {"failed", "aborted"}, "landed": {"complete", "merged"}} {
		_, err = source.ExecContext(t.Context(), `INSERT INTO worker_jobs (id, project_id, parent_session_id, agent_type, status, prompt, brief, scope_json, created_at, merge_status)
			VALUES (?, 'fixture-project', 'sess-default', 'implementer', ?, 'prompt', 'brief', '{"mode":"write"}', '2026-01-01T00:00:00Z', ?)`, id, state[0], state[1])
		testutil.FailErr(t, "seed job "+id, err)
		_, err = source.ExecContext(t.Context(), `INSERT INTO call_reservations(path,agent,session_id,created_at) VALUES('held',?,'sess-default','2026-01-01T00:00:00Z')`, id)
		testutil.FailErr(t, "seed hold of "+id, err)
	}
	testutil.FailErr(t, "close source", source.Close())
	testutil.FailErr(t, "upgrade", UpgradeStaged(t.Context(), path))
	testutil.FailErr(t, "reopen", UpgradeStaged(t.Context(), path))
	upgraded, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open upgraded store", err)
	defer func() { _ = upgraded.Close() }()
	rows, err := upgraded.QueryContext(t.Context(), "SELECT root_id,path,agent FROM call_reservations")
	testutil.FailErr(t, "load holds", err)
	defer func() { _ = rows.Close() }()
	type hold struct{ root, path, agent string }
	remaining := map[hold]bool{{"root-s", " file ", "a"}: true, {"root-p", " file ", "a"}: true, {"root-p", "file", "b"}: true,
		{"root-p", "held", "works"}: true, {"root-p", "held", "waits"}: true}
	for rows.Next() {
		var h hold
		testutil.FailErr(t, "read hold", rows.Scan(&h.root, &h.path, &h.agent))
		if !remaining[h] {
			t.Fatalf("unexpected hold %+v", h)
		}
		delete(remaining, h)
	}
	testutil.FailErr(t, "load holds", rows.Err())
	if len(remaining) > 0 {
		t.Fatalf("lost holds %v", remaining)
	}
}
