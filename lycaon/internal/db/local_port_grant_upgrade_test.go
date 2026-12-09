package db

import (
	"database/sql"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func seedLegacyPortChatGrantRows(t *testing.T, dbPath string) map[string]int {
	t.Helper()
	conn, err := sql.Open("sqlite", dbPath)
	testutil.FailErr(t, "open store for legacy port seed", err)
	defer func() { _ = conn.Close() }()

	var sessionID string
	err = conn.QueryRow(`SELECT id FROM sessions LIMIT 1`).Scan(&sessionID)
	testutil.FailErr(t, "find existing session", err)

	rows := []struct {
		id, cp, delta string
	}{
		{"grant_l_8765", "cp-port-both", fmt.Sprintf(`{"kind":"local_listen_chat","chat_session_id":%q,"listen_ports":[8765],"grant":{"id":"grant_l_8765","scope":"chat","predicate":{"category":"local_listen","pattern":"8765"}}}`, sessionID)},
		{"grant_c_8765", "cp-port-both", fmt.Sprintf(`{"kind":"loopback_connect_chat","chat_session_id":%q,"connect_ports":[8765],"grant":{"id":"grant_c_8765","scope":"chat","predicate":{"category":"loopback_connect","pattern":"8765"}}}`, sessionID)},
		{"grant_l_3000", "cp-port-listen", fmt.Sprintf(`{"kind":"local_listen_chat","chat_session_id":%q,"listen_ports":[3000],"grant":{"id":"grant_l_3000","scope":"chat","predicate":{"category":"local_listen","pattern":"3000"}}}`, sessionID)},
		{"grant_c_9090", "cp-port-connect", fmt.Sprintf(`{"kind":"loopback_connect_chat","chat_session_id":%q,"connect_ports":[9090],"grant":{"id":"grant_c_9090","scope":"chat","predicate":{"category":"loopback_connect","pattern":"9090"}}}`, sessionID)},
	}
	for _, r := range rows {
		_, err := conn.Exec(`INSERT INTO chat_grants (chat_session_id, id, checkpoint_id, delta_json, created_at) VALUES (?, ?, ?, ?, '2026-10-01T00:00:00Z')`,
			sessionID, r.id, r.cp, r.delta)
		testutil.FailErr(t, "insert legacy port chat_grant "+r.id, err)
	}
	return countChatGrantKinds(t, conn)
}

// A revision-4 store (v1.0.3-rc1) with legacy port grants upgrades to
// revision 5, merges same-checkpoint listen and connect rows for one port, and
// enforces the chat_grants CHECK constraint afterwards.
func TestLocalPortGrantUpgradeFromRevision4(t *testing.T) {
	dbPath := copyCorpusStore(t, "1.0.3-rc1")
	before := seedLegacyPortChatGrantRows(t, dbPath)
	t.Logf("revision 4 chat_grants kinds: %v", before)
	testutil.FailErr(t, "upgrade revision 4 store", UpgradeStaged(t.Context(), dbPath))
	verifyUpgradedLocalPortStore(t, dbPath)
}

func verifyUpgradedLocalPortStore(t *testing.T, dbPath string) {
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
	for _, retired := range []string{"local_listen_chat", "loopback_connect_chat"} {
		if after[retired] != 0 {
			t.Fatalf("retired kind %q survived upgrade: %v", retired, after)
		}
	}
	if after["generic_grant"] < 3 {
		t.Fatalf("expected rewritten generic_grant rows, got %v", after)
	}
	// Listen+connect on port 8765 from cp-port-both must merge into 1 row.
	var bothCount int
	testutil.FailErr(t, "count cp-port-both", conn.QueryRow(`SELECT COUNT(*) FROM chat_grants WHERE checkpoint_id = 'cp-port-both'`).Scan(&bothCount))
	if bothCount != 1 {
		t.Fatalf("cp-port-both rows = %d, want 1", bothCount)
	}
	// Retired port kinds written afterwards must be refused by CHECK.
	var sessionID string
	testutil.FailErr(t, "find session", conn.QueryRow(`SELECT id FROM sessions LIMIT 1`).Scan(&sessionID))
	for _, retired := range []string{"local_listen_chat", "loopback_connect_chat"} {
		_, err := conn.Exec(`INSERT INTO chat_grants (chat_session_id, id, checkpoint_id, delta_json, created_at) VALUES (?, ?, 'cp-refused', ?, '2026-10-02T00:00:00Z')`,
			sessionID, "refused_"+retired, fmt.Sprintf(`{"kind":%q}`, retired))
		if err == nil {
			t.Fatalf("CHECK constraint accepted retired kind %q after upgrade", retired)
		}
	}
}
