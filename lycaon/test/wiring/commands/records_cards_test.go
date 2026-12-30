package commands

import (
	"testing"

	"github.com/lycaon/lycaon/internal/toolpresentation"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// The application's own reads get the card of the reader they replace. A
// complete empty read states its zero; a refused one states nothing.
func TestApplicationRecordReadsKeepTheirReadersCard(t *testing.T) {
	run, _ := newSecretSinkRun(t)
	recall, command := toolpresentation.Label("recall"), "Run command"
	cases := []struct {
		name, sql, label string
		state            wire.CommandActivityState
		found            int
	}{
		{"recalled results", "SELECT handle_id, kind FROM observations WHERE kind = 'absent'", recall, wire.CommandActivityStateCompleted, 0},
		{"messages", "SELECT message_id, body FROM messages", recall, wire.CommandActivityStateCompleted, -1},
		{"aggregate", "SELECT count(*) FROM observations", command, wire.CommandActivityStateCompleted, -1},
		{"no records", "SELECT 1", command, wire.CommandActivityStateCompleted, -1},
		{"refused", "DELETE FROM observations", command, "", -1},
	}
	steps := make([]wiring.CitableStep, 0, len(cases))
	for _, tc := range cases {
		steps = append(steps, wiring.CitableStep{Command: `sqlite3 "$db/records.db" "` + tc.sql + `"`})
	}
	for i, out := range recordsTurn(t, run, steps...) {
		tc := cases[i]
		if out.CommandProgram == nil || len(out.CommandProgram.Activities) != 1 {
			t.Fatalf("%s: program = %+v content %s", tc.name, out.CommandProgram, out.Content)
		}
		got := out.CommandProgram.Activities[0]
		found := -1
		if got.Found != nil {
			found = got.Found.Count
		}
		refused := tc.state == "" && got.State != wire.CommandActivityStateCompleted
		if got.Label != tc.label || found != tc.found || (got.State != tc.state && !refused) {
			t.Errorf("%s: card %q %s found %d, want %q %s found %d", tc.name, got.Label, got.State, found, tc.label, tc.state, tc.found)
		}
	}
}
