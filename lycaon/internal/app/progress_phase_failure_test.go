package app

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/app/sessions"
	"github.com/lycaon/lycaon/internal/app/workerruntime"
	"github.com/lycaon/lycaon/internal/app/workflows"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowpersistence "github.com/lycaon/lycaon/internal/workflow/persistence"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
)

func TestPhaseEntryStopsWhenProgressCannotCommit(t *testing.T) {
	database := testdbfixture.Open(t, "phase-progress-failure")
	testdbseed.InsertWorkflowRun(t, database, "parent", "session", testdbseed.DefaultProjectID)
	records := store.NewSQL(database)
	plans := progresstest.Over(database, progress.NewSQLStore(database, records))
	progresstest.SeedRows(t, plans, "session", progresstest.Item{Label: "Retain"})

	_, err := database.ExecContext(t.Context(), `INSERT INTO workflow_runs(id,session_id,project_id,workflow_id,workflow_version,status,current_phase,parent_run_id,created_at,updated_at) SELECT 'child',session_id,project_id,workflow_id,workflow_version,status,current_phase,id,created_at,updated_at FROM workflow_runs WHERE id='parent'`)
	testutil.FailErr(t, "insert child run", err)
	_, err = database.ExecContext(t.Context(), `CREATE TRIGGER refuse_phase_plan BEFORE INSERT ON messages BEGIN SELECT RAISE(ABORT,'unavailable'); END`)
	testutil.FailErr(t, "refuse phase plan row", err)
	manifests, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "load manifests", err)
	wfMgr := workflow.NewManager(workflowpersistence.New(database), records, manifests, nil)
	host := session.NewHost(records, session.Models{Limits: settings.DefaultSessionLimits()}, toolstest.NewRegistry())
	runtime := workerruntime.New(database, nil, worker.WorkersConfig{})
	runtime.SetDependencies(workerruntime.Dependencies{
		Sessions:  &sessions.Runtime{Manager: host},
		Workflows: &workflows.Runtime{Manager: wfMgr},
		Progress:  func() progress.Store { return plans },
	})
	err = runtime.OnWorkflowPhaseEnter(t.Context(), &workflowphases.RunContext{SessionID: "session", RunID: "child", Phase: "work"}, workflowdef.PhaseDef{ID: "work"})
	if err == nil || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("phase entry error = %v, want trigger-specific unavailable failure", err)
	}
	snapshot, err := plans.Snapshot(t.Context(), "session")
	testutil.FailErr(t, "read retained parent plan", err)
	rows, err := records.GetMessages(t.Context(), "session")
	testutil.FailErr(t, "read retained parent transcript", err)
	if snapshot.RunID != "parent" || len(snapshot.Rows) != 1 || snapshot.Rows[0].Label != "Retain" || len(rows) != 1 {
		t.Fatalf("partial phase plan: %+v rows=%d", snapshot, len(rows))
	}

	// Dropping the transcript failure trigger and retrying must adopt the child run
	// and record the removal in the transcript.
	_, err = database.ExecContext(t.Context(), `DROP TRIGGER refuse_phase_plan`)
	testutil.FailErr(t, "drop transcript failure trigger", err)
	testutil.FailErr(t, "retry phase entry after trigger drop", runtime.OnWorkflowPhaseEnter(t.Context(), &workflowphases.RunContext{SessionID: "session", RunID: "child", Phase: "work"}, workflowdef.PhaseDef{ID: "work"}))
	afterSnapshot, err := plans.Snapshot(t.Context(), "session")
	testutil.FailErr(t, "read adopted child plan", err)
	afterRows, err := records.GetMessages(t.Context(), "session")
	testutil.FailErr(t, "read transcript after adoption", err)
	if afterSnapshot.RunID != "child" || len(afterSnapshot.Rows) != 0 {
		t.Fatalf("adopted child plan = %+v, want RunID=child with reset rows", afterSnapshot)
	}
	if len(afterRows) <= len(rows) {
		t.Fatalf("transcript rows after adoption = %d, want removal message appended beyond %d", len(afterRows), len(rows))
	}
}
