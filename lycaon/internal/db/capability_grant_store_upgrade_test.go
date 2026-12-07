package db

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/db/migrations"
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

// TestCapabilityGrantStoreUpgradeFromRevision4AndLocalPortHead verifies D12 end-to-end:
// both a revision-4 store (1.0.3-rc1) and a store at UA07's head shape
// (local-port-grant) upgrade cleanly to the capability-grant-store shape, keep
// SchemaVersion == 5, rewrite socket_chat and direct_ip_chat rows to generic_grant,
// and enforce the updated chat_grants CHECK constraint afterwards.
func TestCapabilityGrantStoreUpgradeFromRevision4AndLocalPortHead(t *testing.T) {
	ctx := t.Context()

	t.Run("revision_4_store", func(t *testing.T) {
		dbPath := copyCorpusStore(t, "1.0.3-rc1")
		before := seedLegacyCapabilityChatGrantRows(t, dbPath)
		t.Logf("rev4 before chat_grants kinds: %v", before)

		testutil.FailErr(t, "UpgradeStaged rev4 -> capability-grant-store", UpgradeStaged(ctx, dbPath))
		verifyUpgradedCapabilityGrantStore(t, dbPath)
	})

	t.Run("previous_head_local_port_grant", func(t *testing.T) {
		dbPath := copyCorpusStore(t, "1.0.3-rc1")

		var released []migrations.Baseline
		testutil.FailErr(t, "decode released baselines", json.Unmarshal(releasedBaselinesJSON, &released))
		resultPaths := migrations.ToolResultPaths()
		steps := []migrations.Step{
			migrations.SourceNamespace(), migrations.PresenceAuthenticators(resultPaths.From), resultPaths,
			migrations.Revision5(migrations.ComposedRecoveryFormatSource()),
		}
		baseReg, err := migrations.New(migrations.ComposedRecoveryFormatSource(), released, steps)
		testutil.FailErr(t, "build base registry", err)
		prevTarget := migrations.Baseline{
			Revision: 5,
			Shape:    "6cfb1dfe42d9974ff345bfe53343316feda84b4803c48b56c4819fb214a52a66",
		}
		prevReg, err := baseReg.WithLocalPortGrant(prevTarget)
		testutil.FailErr(t, "build local-port-grant registry", err)
		testutil.FailErr(t, "upgrade to local-port-grant head", upgradeExistingUsing(ctx, dbPath, UpgradeHooks{}, true, prevReg))

		before := seedLegacyCapabilityChatGrantRows(t, dbPath)
		t.Logf("local-port-grant head before chat_grants kinds: %v", before)

		testutil.FailErr(t, "UpgradeStaged local-port-grant -> capability-grant-store", UpgradeStaged(ctx, dbPath))
		verifyUpgradedCapabilityGrantStore(t, dbPath)
	})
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
	if after["generic_grant"] < 2 {
		t.Fatalf("expected rewritten generic_grant rows, got %v", after)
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
