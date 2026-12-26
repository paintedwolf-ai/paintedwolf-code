package db

import (
	"database/sql"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func seedGenericGrantChatRow(t *testing.T, dbPath string) map[string]int {
	t.Helper()
	conn, err := sql.Open("sqlite", dbPath)
	testutil.FailErr(t, "open store for generic_grant seed", err)
	defer func() { _ = conn.Close() }()

	var sessionID string
	testutil.FailErr(t, "find existing session", conn.QueryRow(`SELECT id FROM sessions LIMIT 1`).Scan(&sessionID))

	delta := fmt.Sprintf(`{"kind":"generic_grant","grant":{"id":"grant_gen_1","scope":"chat","chat_session_id":%q,"predicate":{"category":"host","pattern":"example.com"}}}`, sessionID)
	_, err = conn.Exec(`INSERT INTO chat_grants (chat_session_id, id, checkpoint_id, delta_json, created_at) VALUES (?, 'grant_gen_1', 'cp-gen-1', ?, '2026-10-01T00:00:00Z')`,
		sessionID, delta)
	testutil.FailErr(t, "insert generic_grant chat_grant", err)
	return countChatGrantKinds(t, conn)
}

// A revision-4 store (v1.0.3-rc1) upgrades to revision 5 with generic_grant
// renamed to grant and the chat_grants CHECK constraint enforced.
func TestAuthorityKindsUpgradeFromRevision4(t *testing.T) {
	dbPath := copyCorpusStore(t, "1.0.3-rc1")
	before := seedGenericGrantChatRow(t, dbPath)
	t.Logf("revision 4 chat_grants kinds: %v", before)
	testutil.FailErr(t, "upgrade revision 4 store", UpgradeStaged(t.Context(), dbPath))
	verifyUpgradedAuthorityKindsStore(t, dbPath)
}

func verifyUpgradedAuthorityKindsStore(t *testing.T, dbPath string) {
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
	if after["grant"] < 1 {
		t.Fatalf("expected rewritten grant row, got %v", after)
	}
	for _, retired := range []string{
		"generic_grant", "socket_permit", "socket_chat", "direct_ip_permit", "direct_ip_chat",
		"control_plane_permit", "write_root_chat", "read_path_chat", "local_listen_chat",
		"loopback_connect_chat", "granted_path",
	} {
		if after[retired] != 0 {
			t.Fatalf("retired kind %q survived upgrade: %v", retired, after)
		}
	}
	var sessionID string
	testutil.FailErr(t, "find session", conn.QueryRow(`SELECT id FROM sessions LIMIT 1`).Scan(&sessionID))
	for _, retired := range []string{
		"generic_grant", "socket_chat", "direct_ip_chat", "write_root_chat", "read_path_chat",
		"local_listen_chat", "loopback_connect_chat", "granted_path",
	} {
		_, err := conn.Exec(`INSERT INTO chat_grants (chat_session_id, id, checkpoint_id, delta_json, created_at) VALUES (?, ?, 'cp-refused', ?, '2026-10-02T00:00:00Z')`,
			sessionID, "refused_"+retired, fmt.Sprintf(`{"kind":%q}`, retired))
		if err == nil {
			t.Fatalf("CHECK constraint accepted retired kind %q after upgrade", retired)
		}
	}
}

// A command-network lease from a card that named no folder does not survive the
// upgrade; the chat's other leases do.
func TestUpgradeRemovesCommandNetworkLeasesWithoutAFolder(t *testing.T) {
	path := copyCorpusStore(t, "1.0.3-rc1")
	conn, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open released store", err)
	defer func() { _ = conn.Close() }()
	var session string
	testutil.FailErr(t, "find session", conn.QueryRow(`SELECT id FROM sessions LIMIT 1`).Scan(&session))
	for category, pattern := range map[string]string{"egress_command": "make test", "host": "api.example.test"} {
		delta := fmt.Sprintf(`{"kind":"generic_grant","grant":{"id":%q,"scope":"chat","chat_session_id":%q,"predicate":{"category":%q,"pattern":%q}}}`, "lease-"+category, session, category, pattern)
		_, err := conn.Exec(`INSERT INTO chat_grants (chat_session_id, id, checkpoint_id, delta_json, created_at) VALUES (?, ?, ?, ?, '2026-10-01T00:00:00Z')`,
			session, "lease-"+category, "card-"+category, delta)
		testutil.FailErr(t, "save lease", err)
	}
	testutil.FailErr(t, "close released store", conn.Close())
	testutil.FailErr(t, "upgrade", UpgradeStaged(t.Context(), path))

	upgraded, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open upgraded store", err)
	defer func() { _ = upgraded.Close() }()
	var command, host int
	testutil.FailErr(t, "count leases", upgraded.QueryRow(`SELECT COALESCE(SUM(id = 'lease-egress_command'), 0), COALESCE(SUM(id = 'lease-host'), 0) FROM chat_grants`).Scan(&command, &host))
	if command != 0 || host != 1 {
		t.Fatalf("leases after upgrade: command network = %d, host = %d; want 0 and 1", command, host)
	}
}
