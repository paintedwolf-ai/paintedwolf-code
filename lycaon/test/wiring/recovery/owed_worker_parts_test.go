package recovery

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/test/wiring"
)

// A worker that carries on by itself leaves its idle session alone until it is
// done. The session then hears of all its rounds in one message, in one turn.
func TestAWorkersPartsAreShownWithItsLastRound(t *testing.T) {
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
	model := newOwedModel(owedWorker, owedIdle)
	const parts = 2
	model.parts.Store(parts)
	h := wiring.BuildForTest(t, model.options()...)
	h.Start(t)
	session := startOwedWork(t, h, model)
	model.work.Open()
	testutil.WaitFor(t, "the worker carries on no further", func() bool {
		// A round that carries on opens the next one as it settles.
		var ended bool
		testutil.FailErr(t, "read rounds", h.DB.QueryRowContext(t.Context(),
			`SELECT count(*) > 0 AND count(*) = count(settled_at) FROM worker_rounds`).Scan(&ended))
		return ended
	})
	waitForOwedShown(t, h, session, owedWorker.last())

	if rounds, _ := owedCounts(t, h, session); rounds != parts+1 {
		t.Fatalf("%d rounds were owed, want %d", rounds, parts+1)
	}
	var messages, hostTurns int
	testutil.FailErr(t, "count messages and turns", h.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT count(DISTINCT closed_ref) FROM owed_results WHERE session_id = ?1),
		(SELECT count(*) FROM turns WHERE session_id = ?1 AND origin != 'user')`, session).Scan(&messages, &hostTurns))
	if messages != 1 || hostTurns != 1 {
		t.Fatalf("%d rounds took %d messages and %d turns, want one of each", parts+1, messages, hostTurns)
	}
}
