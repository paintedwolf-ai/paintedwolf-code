package workflow

import (
	"testing"

	"errors"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/progress"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowgates "github.com/lycaon/lycaon/internal/workflow/gates"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
)

func startFanoutRun(t *testing.T) (*RunManager, *db.Store, *progress.SQLStore) {
	t.Helper()
	database := testdbfixture.Open(t, "fanout-progress")
	testdbseed.InsertSessionWithRoot(t, database, "sess-1", testdbseed.DefaultProjectID, t.TempDir())
	sessions := sessionstore.NewSQL(database)
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID: "fanout-test", Version: "1.0.0", AllowedAgents: []string{"path-explorer"},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "plan", CompleteWhen: "gates_satisfied", Gates: []string{"fanout_planned"}, Next: "execute"},
			{ID: "execute", CompleteWhen: "gates_satisfied", Gates: []string{"worker_cycle_ready"}},
		},
	})
	registry := workflowdef.NewRegistry(map[string]workflowdef.Manifest{workflowdef.ManifestKey(manifest.ID, manifest.Version): manifest})
	mgr := NewManager(testRunStore(t, database), sessions, registry, nil)
	plans := progress.NewSQLStore(database, sessions)
	mgr.Fanout.Progress = plans
	_, err := startRun(t.Context(), mgr, "sess-1", manifest.ID, manifest.Version)
	testutil.FailErr(t, "start fanout", err)
	return mgr, database, plans
}

// commitPlan plans one leg for each subject.
func commitPlan(t *testing.T, mgr *RunManager, database *db.Store, operationID string, subjects ...string) error {
	t.Helper()
	run, err := mgr.Store.Runs.ActiveBySession(t.Context(), "sess-1")
	testutil.FailErr(t, "read run", err)
	legs := make([]runstate.FanoutPlanLeg, len(subjects))
	for i, subject := range subjects {
		legs[i] = runstate.FanoutPlanLeg{AgentType: "path-explorer", Subject: subject, Prompt: "Inspect " + subject}
	}
	decided, err := mgr.Fanout.DecidePlan(t.Context(), FanoutRequest{RunID: run.ID, Phase: run.CurrentPhase, OperationID: operationID, Legs: legs})
	testutil.FailErr(t, "decide the plan", err)
	defer decided.Release()
	tx, err := database.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin", err)
	if err := decided.CommitTx(t.Context(), tx); err != nil {
		return errors.Join(err, tx.Rollback())
	}
	testutil.FailErr(t, "commit", tx.Commit())
	return decided.Announce(t.Context())
}

// A plan gives a chat without a checklist one item for each leg, and leaves a
// checklist that the coordinator wrote.
func TestAPlanFillsAnEmptyChecklistOnly(t *testing.T) {
	mgr, database, plans := startFanoutRun(t)
	testutil.FailErr(t, "plan", commitPlan(t, mgr, database, "first", "Auth boundary", "Parser"))
	seeded, err := plans.Snapshot(t.Context(), "sess-1")
	testutil.FailErr(t, "read checklist", err)
	if seeded.OpenStepCount() != 2 || seeded.Rows[0].Label != "leg-1 Auth boundary" || seeded.RunID == "" {
		t.Fatalf("seeded checklist = %+v", seeded)
	}
	testutil.FailErr(t, "plan again", commitPlan(t, mgr, database, "second", "Storage"))
	after, err := plans.Snapshot(t.Context(), "sess-1")
	testutil.FailErr(t, "read checklist again", err)
	if len(after.Rows) != 2 || after.Rows[0].Label != "leg-1 Auth boundary" {
		t.Fatalf("a second plan changed the checklist: %+v", after.Rows)
	}
}

// The plan and its checklist are kept together or not at all.
func TestAPlanWhoseChecklistFailsIsNotKept(t *testing.T) {
	for _, table := range []string{"session_progress", "messages"} {
		t.Run(table, func(t *testing.T) {
			mgr, database, plans := startFanoutRun(t)
			_, err := database.ExecContext(t.Context(), "CREATE TRIGGER refuse_plan BEFORE INSERT ON "+table+" BEGIN SELECT RAISE(ABORT,'unavailable'); END")
			testutil.FailErr(t, "refuse the checklist", err)
			if err := commitPlan(t, mgr, database, "plan", "Auth boundary"); err == nil {
				t.Fatal("a plan without its checklist was kept")
			}
			if planned(t, mgr) {
				t.Fatal("a failed plan opened the phase's gate")
			}
			_, err = database.ExecContext(t.Context(), "DROP TRIGGER refuse_plan")
			testutil.FailErr(t, "allow the checklist", err)
			testutil.FailErr(t, "plan again", commitPlan(t, mgr, database, "plan", "Auth boundary"))
			snapshot, err := plans.Snapshot(t.Context(), "sess-1")
			testutil.FailErr(t, "read checklist", err)
			if !planned(t, mgr) || len(snapshot.Rows) != 1 {
				t.Fatalf("planned = %t, checklist = %+v", planned(t, mgr), snapshot.Rows)
			}
		})
	}
}

func planned(t *testing.T, mgr *RunManager) bool {
	t.Helper()
	run, err := mgr.Store.Runs.ActiveBySession(t.Context(), "sess-1")
	testutil.FailErr(t, "read run", err)
	vars, err := mgr.Store.Runs.GetScaffoldVars(t.Context(), run.ID)
	testutil.FailErr(t, "read gates", err)
	return workflowgates.SatisfiedInVars(vars, "fanout_planned")
}
