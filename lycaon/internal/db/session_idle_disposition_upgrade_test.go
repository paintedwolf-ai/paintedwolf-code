package db

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Every last turn a released store can hold: only a failure states an outcome,
// because an interrupted turn does not record who stopped it.
func TestUpgradeCarriesFailedTurnsToTheirChats(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	source := releasedRevision4Store(t, path)
	want := map[string]string{"no turn": ""}
	for _, status := range []string{"running", "recovering", "complete", "failed", "interrupted"} {
		for _, session := range []string{"idle", "busy"} {
			want[status+" "+session] = ""
		}
	}
	want["failed idle"] = "turn_error"
	for id := range want {
		_, err := source.ExecContext(t.Context(), `INSERT INTO sessions(id,project_id,owner_person_id,posture,created_at,activity_at,updated_at)
			SELECT ?,project_id,owner_person_id,posture,created_at,activity_at,updated_at FROM sessions WHERE id='fixture-session'`, id)
		testutil.FailErr(t, "add chat", err)
	}
	for _, status := range []string{"running", "recovering", "complete", "failed", "interrupted"} {
		for _, session := range []string{"idle", "busy"} {
			id := status + " " + session
			// An earlier failure never speaks for a chat whose last turn ended otherwise.
			for _, turn := range [][2]string{{"earlier " + id, "failed"}, {"last " + id, status}} {
				_, err := source.ExecContext(t.Context(), `INSERT INTO turns(id,session_id,project_id,origin,input_json,status,created_at,updated_at,progressed_at)
					VALUES(?,?,'fixture-project','user','{}',?,'2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`, turn[0], id, turn[1])
				testutil.FailErr(t, "add turn", err)
			}
			_, err := source.ExecContext(t.Context(), `UPDATE sessions SET status=? WHERE id=?`, session, id)
			testutil.FailErr(t, "set chat status", err)
			_, err = source.ExecContext(t.Context(), `INSERT INTO session_turn_heads(session_id,turn_id) VALUES(?,?)`, id, "last "+id)
			testutil.FailErr(t, "set last turn", err)
		}
	}
	testutil.FailErr(t, "close released store", source.Close())
	testutil.FailErr(t, "upgrade", UpgradeStaged(t.Context(), path))

	upgraded, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open upgraded store", err)
	defer upgraded.Close()
	diff, err := BaselineShapeDiff(t.Context(), upgraded)
	testutil.FailErr(t, "compare with fresh store", err)
	if len(diff) != 0 {
		t.Fatalf("upgraded shape differs: %v", diff)
	}
	for id, outcome := range want {
		var got sql.NullString
		testutil.FailErr(t, "read chat", upgraded.QueryRow(`SELECT idle_disposition FROM sessions WHERE id=?`, id).Scan(&got))
		if got.String != outcome || got.Valid != (outcome != "") {
			t.Errorf("chat with last turn %q states %q, want %q", id, got.String, outcome)
		}
	}
}
