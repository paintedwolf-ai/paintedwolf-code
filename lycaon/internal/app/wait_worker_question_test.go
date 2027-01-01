package app

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

// parkedWait runs a wait that parks its call, and returns its lease.
func (a *watchApp) parkedWait(t *testing.T, program string) string {
	t.Helper()
	raw := a.call(t, "command", program, map[string]any{"command": program})
	var parked struct {
		State   string `json:"state"`
		LeaseID string `json:"lease_id"`
	}
	testutil.FailErr(t, "decode "+raw, json.Unmarshal([]byte(raw), &parked))
	if parked.State != "parked" || parked.LeaseID == "" {
		t.Fatalf("%s did not park: %s", program, raw)
	}
	return parked.LeaseID
}

func (a *watchApp) lease(t *testing.T, id string) (status string, winner awaitstore.Condition) {
	t.Helper()
	var stored sql.NullString
	testutil.FailErr(t, "read the wait", a.DB.QueryRowContext(t.Context(), `SELECT status, winner_json FROM wait_leases WHERE id = ?`, id).Scan(&status, &stored))
	if stored.String != "" {
		testutil.FailErr(t, "decode "+stored.String, json.Unmarshal([]byte(stored.String), &winner))
	}
	return status, winner
}

// seedWorking records a worker that has begun its first round.
func (a *watchApp) seedWorking(t *testing.T, child, job string) {
	t.Helper()
	testdbseed.InsertChildSession(t, a.DB, child, a.session.ID)
	_, err := a.DB.ExecContext(t.Context(), `INSERT INTO worker_jobs
		(id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES (?, ?, ?, ?, 'implementer', 'running', 'work', 'work', '2026-05-01T10:00:00Z')`,
		job, a.session.ProjectID, a.session.ID, child)
	testutil.FailErr(t, "insert the job", err)
	testdbseed.InsertWorkerRound(t, a.DB, job)
}

func (a *watchApp) finishWorker(t *testing.T, job string) {
	t.Helper()
	_, err := a.DB.ExecContext(t.Context(), `UPDATE worker_jobs SET status = 'complete' WHERE id = ?`, job)
	testutil.FailErr(t, "finish the job", err)
}

// A query does not show what a running worker asks. So a wait on workers ends
// for the question, and goes on with the command that its result gives. A wait
// on anything else is left alone.
func TestAWorkersQuestionEndsAWaitOnWorkers(t *testing.T) {
	const child, job = "asking-child", "asking-job"
	a := newWatchApp(t)
	ctx := t.Context()
	a.seedWorking(t, child, job)
	asks := func() { a.Sessions.Manager.Coordinator.Workers.MessageNeedsReply(ctx, a.session.ID, job) }

	other := a.parkedWait(t, `wait "SELECT 1 FROM tasks WHERE kind = 'scan'"`)
	asks()
	if status, _ := a.lease(t, other); status != "armed" {
		t.Fatalf("a question ended a wait on scans: %s", status)
	}
	a.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Waits.InterruptSleep(ctx, a.session.ID)

	wait := `wait "SELECT 1 FROM workers WHERE state NOT IN ('planned', 'waiting', 'working', 'asking')"`
	first := a.parkedWait(t, "echo before; "+wait+"; echo after")
	asks()
	status, winner := a.lease(t, first)
	var result struct {
		Stdout string                 `json:"stdout"`
		Resume *commandprogram.Resume `json:"resume"`
	}
	testutil.FailErr(t, "decode "+winner.Report, json.Unmarshal([]byte(winner.Report), &result))
	if status != "resolved" || winner.Outcome != awaitstore.OutcomeInterrupted || result.Stdout != "before\n" || result.Resume == nil || !strings.HasPrefix(result.Resume.Command, wait) {
		t.Fatalf("after the question: %s %+v", status, winner)
	}

	second := a.parkedWait(t, result.Resume.Command)
	a.finishWorker(t, job)
	testutil.WaitFor(t, "the continued wait to end", func() bool {
		status, winner = a.lease(t, second)
		return status == "resolved"
	})
	if !strings.Contains(winner.Report, `after\n`) {
		t.Fatalf("the continued wait ended with %+v", winner)
	}
}
