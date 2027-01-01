package recovery

import (
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// A tool result that shows how work ended settles what the session is owed for
// it: no turn follows. Work that ends after the read still starts one, and so
// does a question the read does not repeat.
func TestAnEndAToolResultShowsStartsNoTurn(t *testing.T) {
	type read struct {
		kind  owedKind
		name  string
		args  func(folder, scanID string) map[string]any
		shows bool
	}
	rows := func(query string) func(string, string) map[string]any {
		return func(folder, scanID string) map[string]any {
			return map[string]any{"command": fmt.Sprintf(query, `sqlite3 -readonly "$db/`+folder+`.db"`, scanID)}
		}
	}
	report := func(string, string) map[string]any {
		return wiring.RowsCommand("SELECT task_id, leg_status, brief FROM worker_reports")
	}
	for _, read := range []read{
		{owedScan, "a count of one scan", rows(`%[1]s "SELECT count(*) FROM scan_findings WHERE scan_id = '%[2]s'"`), true},
		{owedScan, "the totals of one scan", rows(`%[1]s "SELECT severity, finding_count FROM scan_totals('%[2]s')"`), true},
		{owedScan, "rows that name their scan", rows(`%[1]s "SELECT scan_id, state FROM scan_runs" | cat`), true},
		{owedScan, "rows that name no scan", rows(`%[1]s "SELECT state FROM scan_runs"`), false},
		{owedScan, "no row", rows(`%[1]s "SELECT rule_id FROM scan_findings WHERE scan_id = '%[2]s' AND rule_id = 'unknown'"`), false},
		{owedScan, "rows that nobody prints", rows(`%[1]s "SELECT scan_id, state FROM scan_runs" > /dev/null`), false},
		{owedWorker, "the worker's report", report, true},
		{owedQuestion, "the worker's report", report, false},
	} {
		for _, ended := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/%s/ended %t", read.kind, read.name, ended), func(t *testing.T) {
				t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
				model := newOwedModel(read.kind, owedBusy)
				h := wiring.BuildForTest(t, model.options()...)
				h.Start(t)
				session := startOwedWork(t, h, model)
				var folder, scanID string
				testutil.FailErr(t, "read the folder's name", h.DB.QueryRowContext(t.Context(),
					`SELECT root.label FROM sessions chat JOIN project_roots root ON root.project_id = chat.project_id AND root.is_primary = 1 WHERE chat.id = ?`, session).Scan(&folder))
				testutil.FailErr(t, "read the session's scan", h.DB.QueryRowContext(t.Context(),
					`SELECT coalesce(min(scan_id), '') FROM session_scan_bindings WHERE session_id = ?`, session).Scan(&scanID))
				model.read = &wire.ToolCall{ID: "read-end", Name: "command", Args: read.args(folder, scanID)}
				if ended {
					model.work.Open()
					testutil.WaitFor(t, "the end is owed", func() bool { return len(owedBeforeStart(t, h, session)) > 0 })
					model.turn.Open()
				} else {
					model.turn.Open()
					waitForTurnEnd(t, h, session)
					model.work.Open()
				}
				waitForOwedShown(t, h, session, read.kind.last())

				var outcome, shown string
				testutil.FailErr(t, "read what the call showed", h.DB.QueryRowContext(t.Context(),
					`SELECT json_extract(tool_result_json, '$.outcome'), content FROM messages WHERE session_id = ? AND tool_result_call_id = 'read-end'`, session).Scan(&outcome, &shown))
				if ended && outcome != string(wire.ToolResultOutcomeCompleted) {
					t.Fatalf("the read is %s: %s", outcome, shown)
				}
				var byRead, hostTurns int
				testutil.FailErr(t, "count what the read settled", h.DB.QueryRowContext(t.Context(), `SELECT
					(SELECT count(*) FROM owed_results owed JOIN messages shown ON shown.id = owed.closed_ref
					 WHERE owed.session_id = ?1 AND shown.tool_result_call_id = 'read-end'),
					(SELECT count(*) FROM turns WHERE session_id = ?1 AND origin != 'user')`, session).Scan(&byRead, &hostTurns))
				if settled := read.shows && ended; settled != (byRead == 1) || settled != (hostTurns == 0) {
					var order string
					testutil.FailErr(t, "read what came first", h.DB.QueryRowContext(t.Context(), `SELECT group_concat(line, char(10)) FROM (
						SELECT e.created_at || ' ' || m.role || ' ' || m.host_signal_id || ' ' || m.tool_result_call_id ||
							iif(EXISTS (SELECT 1 FROM owed_results WHERE closed_ref = m.id), ' closes the result', '') AS line
						FROM messages m JOIN session_entries e ON e.id = m.entry_id WHERE m.session_id = ?1
						UNION ALL SELECT created_at || ' turn of ' || origin FROM turns WHERE session_id = ?1
						UNION ALL SELECT opened_at || ' result owed' FROM owed_results WHERE session_id = ?1
						ORDER BY line)`, session).Scan(&order))
					t.Fatalf("the read settled %d results and %d turns followed; it showed %q:\n%s", byRead, hostTurns, shown, order)
				}
			})
		}
	}
}
