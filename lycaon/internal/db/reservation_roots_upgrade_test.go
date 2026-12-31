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
	remaining := map[hold]bool{{"root-s", " file ", "a"}: true, {"root-p", " file ", "a"}: true, {"root-p", "file", "b"}: true}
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
