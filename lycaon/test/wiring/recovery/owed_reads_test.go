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
		tool  string
		args  func(scanID string) map[string]any
		shows bool
	}
	scanIDs := func(scanID string) map[string]any { return map[string]any{"scan_ids": []any{scanID}} }
	history := func(string) map[string]any { return map[string]any{"worker": "path-explorer-1"} }
	for _, read := range []read{
		{owedScan, "scan_summary", scanIDs, true},
		{owedScan, "scan_query", scanIDs, true},
		{owedScan, "scan_list", func(string) map[string]any { return map[string]any{} }, true},
		{owedWorker, "worker_history", history, true},
		{owedQuestion, "worker_history", history, false},
	} {
		for _, ended := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/%s/ended %t", read.kind, read.tool, ended), func(t *testing.T) {
				t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
				model := newOwedModel(read.kind, owedBusy)
				h := wiring.BuildForTest(t, model.options()...)
				h.Start(t)
				session := startOwedWork(t, h, model)
				var scanID string
				testutil.FailErr(t, "read the scan", h.DB.QueryRowContext(t.Context(), `SELECT coalesce(min(id), '') FROM code_scans`).Scan(&scanID))
				model.read = &wire.ToolCall{ID: "read-end", Name: read.tool, Args: read.args(scanID)}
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

				var byRead, hostTurns int
				testutil.FailErr(t, "count what the read settled", h.DB.QueryRowContext(t.Context(), `SELECT
					(SELECT count(*) FROM owed_results owed JOIN messages shown ON shown.id = owed.closed_ref
					 WHERE owed.session_id = ?1 AND shown.tool_result_call_id = 'read-end'),
					(SELECT count(*) FROM turns WHERE session_id = ?1 AND origin != 'user')`, session).Scan(&byRead, &hostTurns))
				if settled := read.shows && ended; settled != (byRead == 1) || settled != (hostTurns == 0) {
					var answer string
					testutil.FailErr(t, "read the tool's answer", h.DB.QueryRowContext(t.Context(),
						`SELECT content FROM messages WHERE session_id = ? AND tool_result_call_id = 'read-end'`, session).Scan(&answer))
					t.Fatalf("the read settled %d results and %d turns followed; it answered %s", byRead, hostTurns, answer)
				}
			})
		}
	}
}
