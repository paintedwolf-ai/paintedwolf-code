package commands

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// A step on the records is named by what it asked for. A complete empty read
// states its zero; a refused one states nothing.
func TestApplicationRecordStepsAreNamedByWhatTheyAsked(t *testing.T) {
	run, _ := newSecretSinkRun(t)
	general := recordrelations.UseLabel(recordrelations.RecordsDatabase).Label
	read := func(relation recordrelations.Name) string {
		return recordrelations.ReadLabel(recordrelations.RecordsDatabase, []string{string(relation)}).Label
	}
	insert := recordrelations.ChangeLabel(recordrelations.RecordsDatabase, []wire.CommandDatabaseWrite{{Operation: "plan.insert", Rows: 1}}).Label
	cases := []struct {
		name, sql, label string
		state            wire.CommandActivityState
		found            int
	}{
		{"recalled results", "SELECT handle_id, kind FROM observations WHERE kind = 'absent'", read(recordrelations.Observations), wire.CommandActivityStateCompleted, 0},
		{"messages", "SELECT message_id, body FROM messages", read(recordrelations.Messages), wire.CommandActivityStateCompleted, -1},
		{"aggregate", "SELECT count(*) FROM observations", read(recordrelations.Observations), wire.CommandActivityStateCompleted, -1},
		{"no records", "SELECT 1", general, wire.CommandActivityStateCompleted, -1},
		{"refused", "DELETE FROM observations", general, "", -1},
		{"change", "INSERT INTO plan (label) VALUES ('Check the build')", insert, wire.CommandActivityStateCompleted, -1},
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

// The statement a citation repair offers returns each line a program of several
// commands printed, under its own number, whole and in order.
func TestApplicationCitationRepairReadsProgramOutput(t *testing.T) {
	run, _ := newSecretSinkRun(t)
	run.seed(t, "notes.txt", "alpha\n\ngamma\n")
	recordsTurn(t, run, wiring.CitableStep{Command: "printf 'before\\n'\ncat notes.txt\nprintf 'warned\\n' >&2\nprintf 'after\\n'"})

	statement := schema.RecordRead(recordrelations.ObservationLines, map[string]string{"handle_id": "command#1"})
	out := recordsTurn(t, run, wiring.CitableStep{Command: `sqlite3 -readonly -separator '~' "$db/records.db" "` + statement + `"`})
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

// What commands printed reads back from the records by stream and line, under
// the handle of the command and not of a file it showed. A cut output keeps the
// numbers its lines had and says that it is not whole.
func TestApplicationRecordsHoldCommandOutputByLine(t *testing.T) {
	run, _ := newSecretSinkRun(t)
	const total = 20000
	var long strings.Builder
	for i := range total {
		fmt.Fprintf(&long, "line %d\n", i+1)
	}
	run.seed(t, "long.txt", long.String())
	run.seed(t, "notes.txt", "alpha\n\ngamma\n")
	recordsTurn(t, run,
		wiring.CitableStep{Command: "cat notes.txt; printf 'warned\\n' >&2"},
		wiring.CitableStep{Command: "cat long.txt"},
		wiring.CitableStep{Command: "true"},
		wiring.CitableStep{Command: "echo"},
		wiring.CitableStep{Command: "printf '\\n\\nlast'"},
	)
	out := recordsTurn(t, run, recordsShellStep("records", nil, []string{
		`SELECT 'result', o.kind || '|' || o.tool FROM message_parts p JOIN observations o USING (handle_id) WHERE p.kind = 'tool_result' ORDER BY p.source_seq`,
		`SELECT 'whole', o.handle_id || '|' || o.line_count FROM observations o WHERE o.kind = 'command' AND o.complete`,
		`SELECT 'line', line_no || '|' || stream || '|' || text FROM observation_lines WHERE handle_id = 'command#1' ORDER BY line_no`,
		`SELECT 'blank', handle_id || '|' || line_no || '|' || text FROM observation_lines WHERE handle_id = 'command#4' ORDER BY line_no`,
		`SELECT 'blank', handle_id || '|' || line_no || '|' || text FROM observation_lines WHERE handle_id = 'command#5' ORDER BY line_no`,
		`SELECT 'snippet', replace(snippet, char(10), '/') FROM observations WHERE handle_id = 'command#1'`,
		`SELECT 'cut', min(line_no) || '|' || max(line_no) || '|' || (count(*) < max(line_no)) || '|' || sum(text != 'line ' || line_no) FROM observation_lines WHERE handle_id = 'command#2'`,
	}))
	got := recordsRows(partialStdout(t, out[0], "command"))
	for key, want := range map[string][]string{
		"result":  {"command|command", "command|command", "command|command", "command|command", "command|command"},
		"whole":   {"command#1|4", "command#3|0", "command#4|1", "command#5|3"},
		"blank":   {"command#4|1|", "command#5|1|", "command#5|2|", "command#5|3|last"},
		"line":    {"1|stdout|alpha", "2|stdout|", "3|stdout|gamma", "4|stderr|warned"},
		"snippet": {"alpha//gamma/warned"},
		"cut":     {fmt.Sprintf("1|%d|1|0", total)},
	} {
		if !slices.Equal(got[key], want) {
			t.Errorf("%s = %q, want %q", key, got[key], want)
		}
	}
}

// The lines of an earlier read bring its source location to the request that
// reads them, so the file can still be linked when the first result is gone.
func TestRecordedLinesBringTheLocationOfTheirFile(t *testing.T) {
	run, _ := newSecretSinkRun(t)
	run.seed(t, "notes.txt", "alpha\nbeta\n")
	recordsTurn(t, run, wiring.CitableStep{Command: "cat notes.txt"})
	out := recordsTurn(t, run, wiring.CitableStep{Command: `sqlite3 -readonly "$db/records.db" "SELECT l.handle_id, l.line_no, l.text FROM observation_lines l JOIN observations o USING (handle_id) WHERE o.path = 'notes.txt'"`})
	if got := completedProbeStdout(t, out[0], "command"); !strings.Contains(got, "|1|alpha") {
		t.Fatalf("the read came back as %q", got)
	}
	messages, err := run.h.Store.Transcript.GetMessages(t.Context(), run.session)
	testutil.FailErr(t, "read transcript", err)
	for _, msg := range messages {
		if msg.ToolResult == nil || msg.ToolResult.ToolCallID != out[0].ToolCallID {
			continue
		}
		if msg.SourceContext == nil || !slices.ContainsFunc(msg.SourceContext.Locations, func(at wire.NavigationTarget) bool { return at.Path == "notes.txt" }) {
			t.Fatalf("the answer carries the locations %+v", msg.SourceContext)
		}
		return
	}
	t.Fatal("the answer is not in the transcript")
}
