package instructions

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	api "github.com/lycaon/lycaon/pkg/api"
)

func TestInstructionBootstrapReportsPersistenceFailure(t *testing.T) {
	database := testdbfixture.Open(t, "instruction-progress")
	testdbseed.InsertWorkflowRun(t, database, "run", "session", testdbseed.DefaultProjectID)
	sessions := sessionstore.NewSQL(database)
	plans := progresstest.Over(database, progress.NewSQLStore(database, sessions))
	seed := progresstest.SeedRows(t, plans, "session", progresstest.Item{Label: "Deliver"})
	before := progresstest.UpdateRows(t, plans, "session", progresstest.Change{ID: seed.Rows[0].ID, State: progresstest.State("done")})

	svc := New(sessions.Sessions, sessions.Transcript, nil, nil, nil)
	svc.SetProgress(plans)
	svc.SetWorkflow(&WorkflowDomains{Runs: stubWorkflowRuns{run: &api.WorkflowRun{ID: "run"}}})
	message := api.Message{Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Next request"}
	var events []progress.WriteEvent
	detach := progress.RegisterWriteObserver(func(_ context.Context, event progress.WriteEvent) {
		if event.SessionID == "session" {
			events = append(events, event)
		}
	})
	defer detach()
	_, err := database.ExecContext(t.Context(), `CREATE TRIGGER refuse_bootstrap BEFORE DELETE ON session_progress_items WHEN OLD.session_id='session' BEGIN SELECT RAISE(ABORT,'unavailable'); END`)
	testutil.FailErr(t, "refuse item deletion", err)
	if err := svc.BootstrapProgress(t.Context(), "session", message); err == nil {
		t.Fatal("bootstrap swallowed persistence failure")
	}
	stillThere, err := plans.Snapshot(t.Context(), "session")
	testutil.FailErr(t, "snapshot after failed bootstrap", err)
	if !stillThere.Equal(before) || len(events) != 0 {
		t.Fatalf("failed bootstrap changed plan: %+v", stillThere.Rows)
	}
	_, err = database.ExecContext(t.Context(), `DROP TRIGGER refuse_bootstrap`)
	testutil.FailErr(t, "allow item deletion", err)
	testutil.FailErr(t, "retry bootstrap", svc.BootstrapProgress(t.Context(), "session", message))
	testutil.FailErr(t, "repeat bootstrap", svc.BootstrapProgress(t.Context(), "session", message))
	after, err := plans.Snapshot(t.Context(), "session")
	testutil.FailErr(t, "read cleared plan", err)
	if !after.Missing() || len(events) != 1 || !events[0].Before.Equal(before) || !events[0].After.Equal(after) {
		t.Fatalf("unexpected bootstrap events: %+v", events)
	}
	rows, err := sessions.GetMessages(t.Context(), "session")
	testutil.FailErr(t, "read history", err)
	if len(rows) != 2 || rows[1].ProgressComplete == nil || rows[1].WorkflowRunID != "run" {
		t.Fatalf("bootstrap rows=%+v", rows)
	}
}
