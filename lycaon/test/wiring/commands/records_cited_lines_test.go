package commands

import (
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/test/wiring"
)

// The statement a citation repair offers returns each line a program of several
// commands printed, under its own number, whole and in order.
func TestApplicationCitationRepairReadsProgramOutput(t *testing.T) {
	run, _ := newSecretSinkRun(t)
	run.seed(t, "notes.txt", "alpha\n\ngamma\n")
	recordsTurn(t, run, wiring.CitableStep{Command: "printf 'before\\n'\ncat notes.txt\nprintf 'warned\\n' >&2\nprintf 'after\\n'"})

	statement := schema.RecordRead(recordrelations.ObservationLines, map[string]string{"handle_id": "command#1"})
	out := recordsTurn(t, run, wiring.CitableStep{Command: fmt.Sprintf(`sqlite3 -readonly -separator '~' "$db/records.db" "%s"`, statement)})
	rows := recordsRows(completedProbeStdout(t, out[0], "command"))
	if len(rows) != 1 {
		t.Fatalf("lines of %d sessions, want one: %q", len(rows), rows)
	}
	want := []string{"command#1~1~before", "command#1~2~alpha", "command#1~3~", "command#1~4~gamma", "command#1~5~after", "command#1~6~warned"}
	for _, got := range rows {
		if !slices.Equal(got, want) {
			t.Fatalf("lines = %q, want %q", got, want)
		}
	}
}
