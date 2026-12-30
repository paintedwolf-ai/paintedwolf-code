package migrations

import (
	"bytes"
	"database/sql"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Every stored note derived from a stored carrier names it; any other row
// keeps an empty carrier.
func TestNoteCarrierBackfillsEveryDerivedNote(t *testing.T) {
	database, err := sql.Open("sqlite", ":memory:")
	testutil.FailErr(t, "open note fixture", err)
	t.Cleanup(func() { _ = database.Close() })
	database.SetMaxOpenConns(1)
	_, err = database.Exec(`CREATE TABLE messages(id TEXT PRIMARY KEY, role TEXT NOT NULL, kind TEXT NOT NULL DEFAULT '', content TEXT NOT NULL DEFAULT '', tool_calls_json TEXT) STRICT`)
	testutil.FailErr(t, "create messages", err)
	rows := []struct{ id, role, kind, calls string }{
		{"carrier", "assistant", "", `[{"id":"c1"}]`},
		{"quiet", "assistant", "", ""},
		{api.MidTurnNoteID("carrier"), "assistant", "agent_note", ""},
		{derivedNoteID("agent-note-host:carrier"), "assistant", "agent_note", ""},
		{api.MidTurnNoteID("quiet"), "assistant", "agent_note", ""},
		{api.MidTurnNoteID("compacted"), "assistant", "agent_note", ""},
	}
	for _, row := range rows {
		_, err := database.Exec(`INSERT INTO messages(id, role, kind, tool_calls_json) VALUES (?, ?, ?, NULLIF(?, ''))`, row.id, row.role, row.kind, row.calls)
		testutil.FailErr(t, "seed "+row.id, err)
	}
	tx, err := database.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin", err)
	defer func() { _ = tx.Rollback() }()
	testutil.FailErr(t, "migrate", NoteCarrier().Apply(t.Context(), tx))
	testutil.FailErr(t, "validate", NoteCarrier().Validate(t.Context(), tx))
	for _, row := range rows {
		var carrier string
		testutil.FailErr(t, "read "+row.id, tx.QueryRow(`SELECT note_carrier_id FROM messages WHERE id = ?`, row.id).Scan(&carrier))
		want := ""
		if row.id == api.MidTurnNoteID("carrier") || row.id == derivedNoteID("agent-note-host:carrier") {
			want = "carrier"
		}
		if carrier != want {
			t.Errorf("%s carrier = %q, want %q", row.id, carrier, want)
		}
	}
	if _, err := tx.Exec(`UPDATE messages SET note_carrier_id = 'carrier' WHERE id = 'quiet'`); err == nil {
		t.Fatal("a carrier on a row that is not a note was accepted")
	}
}

func TestNoteCarrierSourceIncludesGoBackfillLogic(t *testing.T) {
	src := NoteCarrier().Source
	if !bytes.Contains(src, []byte("ALTER TABLE")) || !bytes.Contains(src, []byte("func migrateNoteCarrier")) {
		t.Fatalf("NoteCarrier().Source (%d bytes) must include both SQL and Go backfill logic", len(src))
	}
}
