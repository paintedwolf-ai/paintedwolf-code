package commands

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/wiring"
)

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
