package wiring

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// A worker that carries on by itself leaves its idle session alone until it is
// done. The session then hears of all its rounds in one message, in one turn.
func TestAWorkersPartsAreShownWithItsLastRound(t *testing.T) {
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
	model := newOwedModel(owedWorker, owedIdle)
	const parts = 2
	model.parts.Store(parts)
	h := BuildForTest(t, model.options()...)
	h.Start(t)
	session := startOwedWork(t, h, model)
	model.work.Open()
	testutil.WaitFor(t, "every round has ended", func() bool {
		all, _ := owedCounts(t, h, session)
		return all == parts+1
	})
	waitForOwedShown(t, h, session, owedWorker.last())

	var messages, hostTurns int
	testutil.FailErr(t, "count messages and turns", h.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT count(DISTINCT closed_ref) FROM owed_results WHERE session_id = ?1),
		(SELECT count(*) FROM turns WHERE session_id = ?1 AND origin != 'user')`, session).Scan(&messages, &hostTurns))
	if messages != 1 || hostTurns != 1 {
		t.Fatalf("%d rounds took %d messages and %d turns, want one of each", parts+1, messages, hostTurns)
	}
}
