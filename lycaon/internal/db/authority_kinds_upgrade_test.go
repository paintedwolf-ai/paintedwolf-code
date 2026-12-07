package db

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/db/migrations"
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

// TestAuthorityKindsUpgradeFromRevision4AndCapabilityGrantStoreHead verifies D12
// end-to-end: both a revision-4 store (1.0.3-rc1) and a store at UA08's head shape
// (capability-grant-store) upgrade cleanly to the authority-kinds shape, keep
// SchemaVersion == 5, rename generic_grant to grant, and enforce the updated
// chat_grants CHECK constraint afterwards.
func TestAuthorityKindsUpgradeFromRevision4AndCapabilityGrantStoreHead(t *testing.T) {
	ctx := t.Context()

	t.Run("revision_4_store", func(t *testing.T) {
		dbPath := copyCorpusStore(t, "1.0.3-rc1")
		before := seedGenericGrantChatRow(t, dbPath)
		t.Logf("rev4 before chat_grants kinds: %v", before)

		testutil.FailErr(t, "UpgradeStaged rev4 -> authority-kinds", UpgradeStaged(ctx, dbPath))
		verifyUpgradedAuthorityKindsStore(t, dbPath)
	})

	t.Run("previous_head_capability_grant_store", func(t *testing.T) {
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
			Shape:    "123721b8f6666eb0ce0ad0fc29931a8aef6ee2905cca4ab2ab18f893556652fa",
		}
		prevReg, err := baseReg.WithCapabilityGrantStore(prevTarget)
		testutil.FailErr(t, "build capability-grant-store registry", err)
		testutil.FailErr(t, "upgrade to capability-grant-store head", upgradeExistingUsing(ctx, dbPath, UpgradeHooks{}, true, prevReg))

		before := seedGenericGrantChatRow(t, dbPath)
		t.Logf("capability-grant-store head before chat_grants kinds: %v", before)

		testutil.FailErr(t, "UpgradeStaged capability-grant-store -> authority-kinds", UpgradeStaged(ctx, dbPath))
		verifyUpgradedAuthorityKindsStore(t, dbPath)
	})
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
