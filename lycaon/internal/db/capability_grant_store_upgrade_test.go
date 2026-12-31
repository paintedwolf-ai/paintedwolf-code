package db

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func seedLegacyCapabilityChatGrantRows(t *testing.T, dbPath string) map[string]int {
	t.Helper()
	conn, err := sql.Open("sqlite", dbPath)
	testutil.FailErr(t, "open store for legacy capability seed", err)
	defer func() { _ = conn.Close() }()

	var sessionID string
	err = conn.QueryRow(`SELECT id FROM sessions LIMIT 1`).Scan(&sessionID)
	testutil.FailErr(t, "find existing session", err)

	rows := []struct {
		id, cp, delta string
	}{
		{
			"grant_sock_1", "cp-sock-1",
			fmt.Sprintf(`{"kind":"socket_chat","chat_session_id":%q,"action_digest":"act-sock","grant":{"id":"grant_sock_1","scope":"chat","predicate":{"category":"socket_capability","pattern":"d1"}},"sockets":[{"approved_path":"/run/svc.sock","resolved_path":"/run/svc.sock","binding":{"enforcement":"retained_object","id":"inst-1"}}]}`, sessionID),
		},
		{
			"grant_dip_1", "cp-dip-1",
			fmt.Sprintf(`{"kind":"direct_ip_chat","chat_session_id":%q,"grant":{"id":"grant_dip_1","scope":"chat","predicate":{"category":"direct_ip","pattern":"roots:direct"}},"direct_ip_lease":{"ActionDigest":"act-dip","RequestDigest":"req-dip","ConfinementDigest":"conf-dip","ChatConfinementDigest":"roots:direct"}}`, sessionID),
		},
	}
	for _, r := range rows {
		_, err := conn.Exec(`INSERT INTO chat_grants (chat_session_id, id, checkpoint_id, delta_json, created_at) VALUES (?, ?, ?, ?, '2026-10-01T00:00:00Z')`,
			sessionID, r.id, r.cp, r.delta)
		testutil.FailErr(t, "insert legacy capability chat_grant "+r.id, err)
	}
	return countChatGrantKinds(t, conn)
}

// A revision-4 store (v1.0.3-rc1) with legacy socket and direct IP grants
// upgrades to revision 5 with generic_grant records and the chat_grants CHECK
// constraint enforced.
func TestCapabilityGrantStoreUpgradeFromRevision4(t *testing.T) {
	dbPath := copyCorpusStore(t, "1.0.3-rc1")
	before := seedLegacyCapabilityChatGrantRows(t, dbPath)
	t.Logf("revision 4 chat_grants kinds: %v", before)
	testutil.FailErr(t, "upgrade revision 4 store", UpgradeStaged(t.Context(), dbPath))
	verifyUpgradedCapabilityGrantStore(t, dbPath)
}

func verifyUpgradedCapabilityGrantStore(t *testing.T, dbPath string) {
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
	for _, retired := range []string{"socket_chat", "direct_ip_chat", "local_listen_chat", "loopback_connect_chat"} {
		if after[retired] != 0 {
			t.Fatalf("retired kind %q survived upgrade: %v", retired, after)
		}
	}
	if after["grant"] < 2 {
		t.Fatalf("expected rewritten grant rows, got %v", after)
	}
	// Verify each seeded grant preserved its session, checkpoint association, and normalized payload.
	var sessionID string
	testutil.FailErr(t, "find session", conn.QueryRow(`SELECT id FROM sessions LIMIT 1`).Scan(&sessionID))
	for _, want := range []struct {
		id, checkpoint, kind, needle string
	}{
		{"grant_sock_1", "cp-sock-1", "grant", "/run/svc.sock"},
		{"grant_dip_1", "cp-dip-1", "grant", "roots:direct"},
	} {
		var gotCP, gotDelta string
		testutil.FailErr(t, "read upgraded "+want.id, conn.QueryRow(
			`SELECT checkpoint_id, delta_json FROM chat_grants WHERE chat_session_id = ? AND id = ?`,
			sessionID, want.id,
		).Scan(&gotCP, &gotDelta))
		if gotCP != want.checkpoint {
			t.Errorf("%s checkpoint_id = %q, want %q", want.id, gotCP, want.checkpoint)
		}
		if !strings.Contains(gotDelta, `"kind":"`+want.kind+`"`) || !strings.Contains(gotDelta, want.needle) {
			t.Errorf("%s delta_json = %s, want kind %q and %q", want.id, gotDelta, want.kind, want.needle)
		}
	}
	// Valid grant inserts must still be accepted alongside retired-kind refusals.
	_, err = conn.Exec(`INSERT INTO chat_grants (chat_session_id, id, checkpoint_id, delta_json, created_at) VALUES (?, 'valid_after_upgrade', 'cp-valid', '{"kind":"grant"}', '2026-10-02T00:00:00Z')`, sessionID)
	testutil.FailErr(t, "insert valid grant after upgrade", err)
	// Retired capability kinds written afterwards must be refused by CHECK.
	for _, retired := range []string{"socket_chat", "direct_ip_chat"} {
		_, err := conn.Exec(`INSERT INTO chat_grants (chat_session_id, id, checkpoint_id, delta_json, created_at) VALUES (?, ?, 'cp-refused', ?, '2026-10-02T00:00:00Z')`,
			sessionID, "refused_"+retired, fmt.Sprintf(`{"kind":%q}`, retired))
		if err == nil {
			t.Fatalf("CHECK constraint accepted retired kind %q after upgrade", retired)
		}
	}
}
