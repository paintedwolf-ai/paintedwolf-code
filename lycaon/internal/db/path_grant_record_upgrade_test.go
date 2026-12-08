package db

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db/migrations"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/testutil"
)

func copyCorpusStore(t *testing.T, version string) string {
	t.Helper()
	src := filepath.Join(releasedCorpusRoot, version, "store.db")
	raw, err := os.ReadFile(src)
	testutil.FailErr(t, "read corpus store "+version, err)
	dst := filepath.Join(t.TempDir(), "store.db")
	testutil.FailErr(t, "write corpus copy", os.WriteFile(dst, raw, 0o600))
	return dst
}

func seedLegacyChatGrantRows(t *testing.T, dbPath string, root string) map[string]int {
	t.Helper()
	conn, err := sql.Open("sqlite", dbPath)
	testutil.FailErr(t, "open store for legacy seed", err)
	defer func() { _ = conn.Close() }()

	var sessionID string
	err = conn.QueryRow(`SELECT id FROM sessions LIMIT 1`).Scan(&sessionID)
	testutil.FailErr(t, "find existing session", err)

	readFile := filepath.Join(root, "key.pem")
	rows := []struct {
		id, cp, delta string
	}{
		{"grant_wr_1", "cp-wr-1", fmt.Sprintf(`{"kind":"write_root_chat","chat_session_id":%q,"write_roots":[%q],"grant":{"id":"grant_wr_1","scope":"chat","predicate":{"category":"write_root","pattern":%q}}}`, sessionID, root, root)},
		{"grant_wr_dup", "cp-wr-1", fmt.Sprintf(`{"kind":"generic_grant","grant":{"id":"grant_wr_dup","scope":"chat","chat_session_id":%q,"predicate":{"category":"write_root","pattern":%q}}}`, sessionID, root)},
		{"grant_rp_1", "cp-rp-1", fmt.Sprintf(`{"kind":"read_path_chat","chat_session_id":%q,"read_paths":[%q],"grant":{"id":"grant_rp_1","scope":"chat","predicate":{"category":"read_path","pattern":%q}}}`, sessionID, readFile, readFile)},
		{"grant_gp_1", "cp-gp-1", fmt.Sprintf(`{"kind":"granted_path","chat_session_id":%q,"granted_path":{"path":%q,"write":false,"tree":true},"grant":{"id":"grant_gp_1","scope":"chat","predicate":{"category":"path","pattern":%q}}}`, sessionID, root, root)},
		{"grant_sock_1", "cp-sock-1", fmt.Sprintf(`{"kind":"socket_chat","chat_session_id":%q,"grant":{"id":"grant_sock_1","scope":"chat","predicate":{"category":"socket_path","pattern":"/tmp/test.sock"}}}`, sessionID)},
		{"quiet_ua03", "cp-q-1", fmt.Sprintf(`{"kind":"ask_quiet","chat_session_id":%q,"ask_quiet":{"id":"quiet_ua03","key":"k","label":"l"}}`, sessionID)},
	}
	for _, r := range rows {
		_, err := conn.Exec(`INSERT INTO chat_grants (chat_session_id, id, checkpoint_id, delta_json, created_at) VALUES (?, ?, ?, ?, '2026-10-01T00:00:00Z')`,
			sessionID, r.id, r.cp, r.delta)
		testutil.FailErr(t, "insert legacy chat_grant "+r.id, err)
	}
	return countChatGrantKinds(t, conn)
}

func countChatGrantKinds(t *testing.T, conn *sql.DB) map[string]int {
	t.Helper()
	rows, err := conn.Query(`SELECT json_extract(delta_json, '$.kind'), COUNT(*) FROM chat_grants GROUP BY json_extract(delta_json, '$.kind')`)
	testutil.FailErr(t, "count chat_grant kinds", err)
	defer func() { _ = rows.Close() }()
	counts := map[string]int{}
	for rows.Next() {
		var kind string
		var n int
		testutil.FailErr(t, "scan kind count", rows.Scan(&kind, &n))
		counts[kind] = n
	}
	testutil.FailErr(t, "iterate kind counts", rows.Err())
	return counts
}

// TestPathGrantRecordUpgradeFromRevision4AndPreviousHead verifies D12 end-to-end:
// a revision-4 store (v1.0.3-rc1) and both previous revision-5 shapes with rows
// of every old kind upgrade to the path-grant-record shape, retain revision 5,
// and enforce the chat_grants CHECK constraint afterwards.
func TestPathGrantRecordUpgradeFromRevision4AndPreviousHead(t *testing.T) {
	ctx := t.Context()
	root := pathgrant.Canonical(t.TempDir())

	t.Run("revision_4_store", func(t *testing.T) {
		dbPath := copyCorpusStore(t, "1.0.3-rc1")
		before := seedLegacyChatGrantRows(t, dbPath, root)
		t.Logf("rev4 before chat_grants kinds: %v", before)

		testutil.FailErr(t, "UpgradeStaged rev4 -> path-grant-record", UpgradeStaged(ctx, dbPath))
		verifyUpgradedPathGrantStore(t, dbPath)
	})

	var released []migrations.Baseline
	testutil.FailErr(t, "decode released baselines", json.Unmarshal(releasedBaselinesJSON, &released))
	resultPaths := migrations.ToolResultPaths()
	steps := []migrations.Step{
		migrations.SourceNamespace(), migrations.PresenceAuthenticators(resultPaths.From), resultPaths,
		migrations.Revision5(migrations.ComposedRecoveryFormatSource()),
	}
	for _, prior := range []struct {
		name, shape string
		extend      func(*migrations.Registry, migrations.Baseline) (*migrations.Registry, error)
	}{
		{"session_delete_reclamations", "4a11c8aa801cdc94df38e339d9426b292f5ae76a85bb4a0e90df18499810eff6", (*migrations.Registry).WithSessionDeleteReclamations},
		{"checkpoint_family_scopes", "f3a6d62659eb067bca3fd4034003186c7a98aa610badb8b11e363c6dbb84e795", (*migrations.Registry).WithCheckpointFamilyScopes},
	} {
		t.Run(prior.name, func(t *testing.T) {
			dbPath := copyCorpusStore(t, "1.0.3-rc1")
			baseReg, err := migrations.New(migrations.ComposedRecoveryFormatSource(), released, steps)
			testutil.FailErr(t, "build base registry", err)
			prevReg, err := prior.extend(baseReg, migrations.Baseline{Revision: 5, Shape: prior.shape})
			testutil.FailErr(t, "build previous shape registry", err)
			testutil.FailErr(t, "upgrade to previous shape", upgradeExistingUsing(ctx, dbPath, UpgradeHooks{}, true, prevReg))

			before := seedLegacyChatGrantRows(t, dbPath, root)
			t.Logf("before chat_grants kinds: %v", before)
			testutil.FailErr(t, "upgrade previous shape to path-grant-record", UpgradeStaged(ctx, dbPath))
			verifyUpgradedPathGrantStore(t, dbPath)
		})
	}
}

func verifyUpgradedPathGrantStore(t *testing.T, dbPath string) {
	t.Helper()
	ctx := t.Context()
	if SchemaVersion != 5 {
		t.Fatalf("SchemaVersion = %d, want 5", SchemaVersion)
	}
	conn, err := sql.Open("sqlite", dbPath)
	testutil.FailErr(t, "open upgraded store", err)
	defer func() { _ = conn.Close() }()

	plan, err := PlanUpgrade(ctx, conn)
	testutil.FailErr(t, "PlanUpgrade after upgrade", err)
	if plan.Required() {
		t.Fatalf("upgraded store still requires upgrade: %+v", plan)
	}
	after := countChatGrantKinds(t, conn)
	t.Logf("after chat_grants kinds: %v", after)
	for _, retired := range []string{"write_root_chat", "read_path_chat", "granted_path"} {
		if after[retired] != 0 {
			t.Fatalf("retired kind %q survived upgrade: %v", retired, after)
		}
	}
	if after["generic_grant"] < 3 {
		t.Fatalf("expected rewritten generic_grant rows, got %v", after)
	}
	// Duplicate cp-wr-1 grant must be deduplicated to 1 row.
	var dupCount int
	testutil.FailErr(t, "count cp-wr-1", conn.QueryRow(`SELECT COUNT(*) FROM chat_grants WHERE checkpoint_id = 'cp-wr-1'`).Scan(&dupCount))
	if dupCount != 1 {
		t.Fatalf("cp-wr-1 rows = %d, want 1", dupCount)
	}
	// Retired kind written afterwards must be refused by CHECK.
	var sessionID string
	testutil.FailErr(t, "find session", conn.QueryRow(`SELECT id FROM sessions LIMIT 1`).Scan(&sessionID))
	for _, retired := range []string{"write_root_chat", "read_path_chat", "granted_path"} {
		_, err := conn.Exec(`INSERT INTO chat_grants (chat_session_id, id, checkpoint_id, delta_json, created_at) VALUES (?, ?, 'cp-refused', ?, '2026-10-02T00:00:00Z')`,
			sessionID, "refused_"+retired, fmt.Sprintf(`{"kind":%q}`, retired))
		if err == nil {
			t.Fatalf("CHECK constraint accepted retired kind %q after upgrade", retired)
		}
	}
}
