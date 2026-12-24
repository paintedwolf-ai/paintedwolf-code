package db

import (
	"database/sql"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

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
