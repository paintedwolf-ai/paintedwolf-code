package db

import (
	"database/sql"
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// A decision that waits for its call's result in a released store still goes
// with that result after the upgrade.
func TestUpgradeKeepsWaitingDecisions(t *testing.T) {
	for _, release := range []string{"1.0.0", "1.0.3-rc1"} {
		t.Run(release, func(t *testing.T) {
			dbPath := copyCorpusStore(t, release)
			conn, err := sql.Open("sqlite", dbPath)
			testutil.FailErr(t, "open released store", err)
			var sessionID string
			testutil.FailErr(t, "find session", conn.QueryRow(`SELECT id FROM sessions LIMIT 1`).Scan(&sessionID))
			want := map[string]string{}
			for i := range 2 {
				call := fmt.Sprintf("call-%d", i)
				want[call] = fmt.Sprintf(`{"checkpoint_id":"checkpoint-%d","status":"approved"}`, i)
				_, err := conn.Exec(`INSERT INTO checkpoint_decision_stamps (session_id, tool_call_id, decision_json, created_at) VALUES (?, ?, ?, '2026-10-01T00:00:00Z')`, sessionID, call, want[call])
				testutil.FailErr(t, "seed waiting decision", err)
			}
			testutil.FailErr(t, "close released store", conn.Close())

			testutil.FailErr(t, "upgrade", UpgradeStaged(t.Context(), dbPath))

			conn, err = sql.Open("sqlite", dbPath)
			testutil.FailErr(t, "open upgraded store", err)
			defer func() { _ = conn.Close() }()
			for call, decision := range want {
				got, err := New(conn).ListCallCheckpointDecisions(t.Context(), ListCallCheckpointDecisionsParams{SessionID: sessionID, ToolCallID: call})
				testutil.FailErr(t, "read waiting decisions", err)
				if !slices.Equal(got, []string{decision}) {
					t.Errorf("%s waits with %v, want %s", call, got, decision)
				}
			}
		})
	}
}
