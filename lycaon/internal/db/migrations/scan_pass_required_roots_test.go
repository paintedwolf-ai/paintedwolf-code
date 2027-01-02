package migrations

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestScanPassRequiredRootsAssignsSingleEligibleRootOrNone(t *testing.T) {
	database, err := sql.Open("sqlite", ":memory:")
	testutil.FailErr(t, "open store", err)
	defer func() { _ = database.Close() }()
	database.SetMaxOpenConns(1)

	_, err = database.ExecContext(t.Context(), `
		CREATE TABLE project_roots (
			id TEXT PRIMARY KEY, project_id TEXT NOT NULL, path TEXT NOT NULL,
			kind TEXT NOT NULL, added_at TEXT NOT NULL
		) STRICT;
		CREATE TABLE security_full_passes (
			id TEXT PRIMARY KEY, canonical_path TEXT NOT NULL, scanners_json TEXT NOT NULL,
			trigger TEXT NOT NULL, requested_at TEXT NOT NULL
		) STRICT;
		CREATE TABLE scan_series (
			canonical_path TEXT PRIMARY KEY
		) STRICT;

		INSERT INTO project_roots (id, project_id, path, kind, added_at) VALUES
			('root-one', 'proj-1', '/repo/one', 'primary', '2026-01-01T00:00:00Z'),
			('root-late', 'proj-2', '/repo/late', 'primary', '2026-03-01T00:00:00Z'),
			('root-dup-a', 'proj-3', '/repo/dup', 'primary', '2026-01-01T00:00:00Z'),
			('root-dup-b', 'proj-4', '/repo/dup', 'primary', '2026-01-02T00:00:00Z'),
			('root-out', 'proj-5', '/repo/out', 'outside', '2026-01-01T00:00:00Z');

		INSERT INTO security_full_passes (id, canonical_path, scanners_json, trigger, requested_at) VALUES
			('pass-matched', '/repo/one', '["s1","s2"]', 'manual', '2026-02-01T00:00:00Z'),
			('pass-before-root', '/repo/late', '["s1"]', 'manual', '2026-02-01T00:00:00Z'),
			('pass-ambiguous', '/repo/dup', '["s1"]', 'manual', '2026-02-01T00:00:00Z'),
			('pass-outside', '/repo/out', '["s1"]', 'manual', '2026-02-01T00:00:00Z');
	`)
	testutil.FailErr(t, "seed pre-migration passes", err)

	tx, err := database.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin", err)
	testutil.FailErr(t, "apply ScanPassRequiredRoots", ScanPassRequiredRoots().Apply(t.Context(), tx))
	testutil.FailErr(t, "commit", tx.Commit())

	var matchedRaw string
	testutil.FailErr(t, "read matched pass", database.QueryRow(`SELECT required_roots_json FROM security_full_passes WHERE id = 'pass-matched'`).Scan(&matchedRaw))
	var roots []passRoot
	testutil.FailErr(t, "decode matched roots", json.Unmarshal([]byte(matchedRaw), &roots))
	life := sha256.Sum256([]byte("root-one\x00/repo/one"))
	wantIncarnation := hex.EncodeToString(life[:8])
	if len(roots) != 1 || roots[0].RootID != "root-one" || roots[0].ProjectID != "proj-1" ||
		roots[0].CanonicalPath != "/repo/one" || roots[0].Incarnation != wantIncarnation || string(roots[0].Scanners) != `["s1","s2"]` {
		t.Fatalf("matched required_roots_json = %s, want single root-one with incarnation %s", matchedRaw, wantIncarnation)
	}

	for _, id := range []string{"pass-before-root", "pass-ambiguous", "pass-outside"} {
		var raw string
		testutil.FailErr(t, "read "+id, database.QueryRow(`SELECT required_roots_json FROM security_full_passes WHERE id = ?`, id).Scan(&raw))
		if raw != "[]" {
			t.Errorf("%s required_roots_json = %s, want []", id, raw)
		}
	}
}
