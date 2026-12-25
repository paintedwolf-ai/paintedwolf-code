package app

import (
	"testing"

	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

// The app stopped while a command's files were still being compared. The next
// process tells the agent once, however often it recovers.
func TestARestartTellsTheAgentOnceWhatItsCommandLeftOpen(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	cfg := testBuildConfig(t, configlayout.FindModuleRoot())
	seed, err := db.Open(cfg.DBPath)
	testutil.FailErr(t, "open store", err)
	testdbseed.InsertProject(t, seed, testdbseed.DefaultProjectID)
	testdbseed.InsertSessionWithRoot(t, seed, "s1", testdbseed.DefaultProjectID, t.TempDir())
	testdbseed.InsertSessionEntry(t, seed, "entry-1", "s1", 1)
	_, err = seed.ExecContext(t.Context(), `INSERT INTO source_command_windows (id, project_id, session_id, tool_call_id, tool_name, command_line, state, ordinal, started_ts)
		VALUES ('window-1', ?, 's1', 'call-1', 'command', 'make', 'running', 1, '2026-01-01T00:00:00Z')`, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "seed running window", err)
	_, err = seed.ExecContext(t.Context(), `INSERT INTO messages (id, entry_id, session_id, role, content, origin, authority, trust_tier, tool_result_json, ord, ts)
		VALUES ('m1', 'entry-1', 's1', 'tool', 'done', 'tool', 'none', 'untrusted',
			'{"tool":"command","tool_call_id":"call-1","card_facts":[{"kind":"source_observation","source_windows":["window-1"]}]}', 1, '2026-01-01T00:00:01Z')`)
	testutil.FailErr(t, "seed published result", err)
	testutil.FailErr(t, "close store", seed.Close())

	app, err := Build(t.Context(), cfg)
	testutil.FailErr(t, "Build failed", err)
	t.Cleanup(func() { _ = app.Close() })
	for range 2 {
		report, err := app.recovery.Run(t.Context(), bootrecovery.PhaseServe)
		testutil.FailErr(t, "run recovery", err)
		testutil.FailErr(t, "settle recovery", report.Err())
		testutil.FailErr(t, "open a turn", app.Sessions.Manager.Coordinator.Guidance.DeliverPending(t.Context(), "s1"))
		var told int
		testutil.FailErr(t, "count reports", app.DB.QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM messages WHERE session_id = 's1' AND host_signal_id = ?`, lateObservationSignal("call-1")).Scan(&told))
		if told != 1 {
			t.Fatalf("the agent was told %d times, want 1", told)
		}
	}
}
