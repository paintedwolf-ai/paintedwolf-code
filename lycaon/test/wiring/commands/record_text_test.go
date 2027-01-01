package commands

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// recordTexts hold what a shell, SQL or JSON would read as its own syntax.
var recordTexts = map[string]string{
	"quotes":         `It's the "first" one, isn't it? '' "" \' \"`,
	"lines":          "First line.\n\n  Indented line.\n\tTabbed line.\nLast line.",
	"shell":          "Run `make check` with $HOME, ${db}, $(pwd), $((1+1)), !! and a trailing \\\nnext line",
	"json":           `{"goal":"nested","list":["a","b\n"],"path":"C:\\dir"}`,
	"statement ends": "one;\ntwo;\n'); DROP TABLE workers; --\nCOMMIT;\n/* open\nafter",
	"shell commands": "before\n.quit\n.read notes.txt\n/\ngo\nEOF\nafter",
	"parameters":     "?1 :name @name $name ? %s {{ goal }} {% if x %}",
	"markup":         "# Title\n\n- `a | b`\n\n```sql\nSELECT 'x';\n```\n<worker>&amp;</worker>",
	"letters":        "Größe, 日本語, עברית, 🐺, e\u0301",
}

func sqlText(text string) string { return "'" + strings.ReplaceAll(text, "'", "''") + "'" }

// Text in a record is the text that was written, through a quoted heredoc whose
// JSON is built by functions, and through Python with parameters.
func TestLongTextReachesARecordAsWritten(t *testing.T) {
	p := newProgramHost(t)
	forms := map[string]func(text string) string{
		"sqlite3": func(text string) string {
			q := sqlText(text)
			return "sqlite3 \"$db/records.db\" <<'SQL'\n" +
				"INSERT INTO workers(name, agent_type, scope, shared_context, brief)\n" +
				"VALUES ('one', 'path-explorer', json_object('mode', 'read'), " + q + ",\n" +
				"  json_object('goal', " + q + ", 'done_when', json_array(" + q + ", 'The notes are read')));\nSQL"
		},
		"python": func(text string) string {
			literal, err := json.Marshal(text)
			testutil.FailErr(t, "write the Python text", err)
			return fmt.Sprintf(`python3 <<'PY'
import json, os, sqlite3
text = json.loads(r'''%s''')
with sqlite3.connect(os.environ["db"] + "/records.db") as records:
    records.execute(
        "INSERT INTO workers(name, agent_type, scope, shared_context, brief) VALUES (?, ?, ?, ?, ?)",
        ("one", "path-explorer", json.dumps({"mode": "read"}), text, json.dumps({"goal": text, "done_when": [text, "The notes are read"]})),
    )
PY`, strings.ReplaceAll(string(literal), "'", `\u0027`))
		},
	}
	for form, program := range forms {
		for name, text := range recordTexts {
			t.Run(form+"/"+name, func(t *testing.T) {
				s := p.startsWorkers(t, program(text), wire.CreateSessionRequest{}, "  - category: tool\n    pattern: task\n    effect: allow\n")
				testutil.FailErr(t, "prompt", s.prompt(t.Context()))
				stored := s.column(t, `SELECT brief FROM worker_jobs WHERE parent_session_id = ?`)
				if len(stored) != 1 {
					t.Fatalf("stored %d briefs: %s", len(stored), s.toolText(t))
				}
				var brief wire.WorkerTaskCharter
				testutil.FailErr(t, "decode the brief", json.Unmarshal([]byte(stored[0]), &brief))
				if brief.Goal != text || len(brief.DoneWhen) != 2 || brief.DoneWhen[0] != text || brief.SharedContext != text {
					t.Errorf("stored brief = %s, want goal, first item and shared context %q", stored[0], text)
				}
			})
		}
	}
}
