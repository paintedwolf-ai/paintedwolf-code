package db

import (
	"database/sql"
	"fmt"
	"slices"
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
	// Retired capability kinds written afterwards must be refused by CHECK.
	var sessionID string
	testutil.FailErr(t, "find session", conn.QueryRow(`SELECT id FROM sessions LIMIT 1`).Scan(&sessionID))
	for _, retired := range []string{"socket_chat", "direct_ip_chat"} {
		_, err := conn.Exec(`INSERT INTO chat_grants (chat_session_id, id, checkpoint_id, delta_json, created_at) VALUES (?, ?, 'cp-refused', ?, '2026-10-02T00:00:00Z')`,
			sessionID, "refused_"+retired, fmt.Sprintf(`{"kind":%q}`, retired))
		if err == nil {
			t.Fatalf("CHECK constraint accepted retired kind %q after upgrade", retired)
		}
	}
}

// Upgrading keeps the chat leases a released card named and removes the ones it
// did not.
func TestUpgradeKeepsOnlyChatLeasesTheirCardNamed(t *testing.T) {
	const service = "writes required by the reviewed local service"
	leases := []struct {
		id, card, category, coverage string
		kept                         bool
	}{
		{"direct-on-combined-card", `[{"kind":"socket"},{"kind":"direct_ip"}]`, "direct_ip", "direct network access", false},
		{"direct-on-own-card", `[{"kind":"direct_ip"}]`, "direct_ip", "direct network access", true},
		{"socket-on-combined-card", `[{"kind":"socket"},{"kind":"direct_ip"}]`, "socket_capability", "the listed sockets", true},
		{"service-writes", `[{"kind":"socket"}]`, "write_root", service, false},
		{"named-writes", `[{"kind":"path"}]`, "write_root", "writes within the folder", true},
	}
	for _, version := range []string{"1.0.2", "1.0.3-rc1"} {
		t.Run(version, func(t *testing.T) {
			path := copyCorpusStore(t, version)
			conn, err := sql.Open("sqlite", path)
			testutil.FailErr(t, "open released store", err)
			defer func() { _ = conn.Close() }()
			var session, project string
			testutil.FailErr(t, "find session", conn.QueryRow(`SELECT id, project_id FROM sessions LIMIT 1`).Scan(&session, &project))
			var want []string
			for _, lease := range leases {
				_, err := conn.Exec(`INSERT INTO checkpoints (id, session_id, project_id, kind, status, payload_json, created_at) VALUES (?, ?, ?, 'tool_approval', 'approved', ?, '2026-10-01T00:00:00Z')`,
					"card-"+lease.id, session, project, fmt.Sprintf(`{"approval_plan":{"id":"plan","action_digest":"a","stage":"pre_spawn","recommended_option_id":"once","subject":{"targets":%s},"options":[{"id":"once","authority":[{"kind":"current_action"}]}]}}`, lease.card))
				testutil.FailErr(t, "save card", err)
				_, err = conn.Exec(`INSERT INTO chat_grants (chat_session_id, id, checkpoint_id, delta_json, created_at) VALUES (?, ?, ?, ?, '2026-10-01T00:00:00Z')`,
					session, lease.id, "card-"+lease.id, releasedLeaseDelta(session, lease.id, lease.category, lease.coverage))
				testutil.FailErr(t, "save lease", err)
				if lease.kept {
					want = append(want, lease.id)
				}
			}
			testutil.FailErr(t, "close released store", conn.Close())
			testutil.FailErr(t, "upgrade", UpgradeStaged(t.Context(), path))

			upgraded, err := sql.Open("sqlite", path)
			testutil.FailErr(t, "open upgraded store", err)
			defer func() { _ = upgraded.Close() }()
			rows, err := upgraded.Query(`SELECT id FROM chat_grants WHERE checkpoint_id LIKE 'card-%' ORDER BY id`)
			testutil.FailErr(t, "read leases", err)
			defer func() { _ = rows.Close() }()
			var got []string
			for rows.Next() {
				var id string
				testutil.FailErr(t, "read lease", rows.Scan(&id))
				got = append(got, id)
			}
			testutil.FailErr(t, "read leases", rows.Err())
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Fatalf("leases after upgrade = %v, want %v", got, want)
			}
		})
	}
}

func releasedLeaseDelta(session, id, category, coverage string) string {
	grant := fmt.Sprintf(`"grant":{"id":%q,"scope":"chat","coverage":%q,"predicate":{"category":%q,"pattern":"/srv/state"}}`, id, coverage, category)
	switch category {
	case "direct_ip":
		return fmt.Sprintf(`{"kind":"direct_ip_chat","chat_session_id":%q,%s,"direct_ip_lease":{"ActionDigest":"a","RequestDigest":"r","ConfinementDigest":"c","ChatConfinementDigest":"roots:direct"}}`, session, grant)
	case "socket_capability":
		return fmt.Sprintf(`{"kind":"socket_chat","chat_session_id":%q,"action_digest":"a",%s,"sockets":[{"approved_path":"/run/svc.sock","resolved_path":"/run/svc.sock","binding":{"enforcement":"retained_object","id":"inst-1"}}]}`, session, grant)
	default:
		return fmt.Sprintf(`{"kind":"write_root_chat","chat_session_id":%q,%s,"write_roots":["/srv/state"]}`, session, grant)
	}
}
