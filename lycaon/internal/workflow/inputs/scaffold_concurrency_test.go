package inputs

import (
	"testing"

	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowpersistence "github.com/lycaon/lycaon/internal/workflow/persistence"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestScaffoldWritersKeepEachOthersChanges(t *testing.T) {
	const (
		sessionID = "chat"
		seeded    = "plans/seeded.md"
		launch    = "plans/launch.md"
		moved     = "plans/moved.md"
	)
	scaffoldOn := func(database db.ReadHandle) *Scaffold {
		return &Scaffold{Store: workflowpersistence.NewSessionScaffoldSQLStore(database)}
	}
	propose := func(database db.ReadHandle) error {
		return scaffoldOn(database).NoteWorkflowStartProposal(t.Context(), sessionID, "plan", "1.0.1")
	}
	pathWriters := map[string]struct {
		write func(db.ReadHandle) error
		want  string
	}{
		"set": {want: launch, write: func(database db.ReadHandle) error {
			return scaffoldOn(database).SetPendingBlueprintLaunchPath(t.Context(), sessionID, launch)
		}},
		"move": {want: moved, write: func(database db.ReadHandle) error {
			repositories, sessions := workflowpersistence.New(database), store.NewSQL(database)
			repositories.Transactions.SetSessionPersistence(sessions.Sessions, sessions.Transcript)
			_, err := repositories.Blueprints.CommitMove(t.Context(), blueprint.Move{ProjectID: testdbseed.DefaultProjectID, From: seeded, To: moved})
			return err
		}},
	}
	for name, path := range pathWriters {
		orders := map[string][2]func(db.ReadHandle) error{
			"proposal before " + name: {propose, path.write},
			name + " before proposal": {path.write, propose},
		}
		for order, writes := range orders {
			t.Run(order, func(t *testing.T) {
				database := testdbfixture.Open(t, "scaffold.db")
				testdbseed.InsertSession(t, database, sessionID, testdbseed.DefaultProjectID)
				scaffold := scaffoldOn(database)
				testutil.FailErr(t, "bind run", workflowpersistence.New(database).State.CreateState(t.Context(), &api.WorkflowRun{
					SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID, WorkflowID: "plan", WorkflowVersion: "1.0.1",
					Status: api.WorkflowRunStatusRunning, CurrentPhase: "research", BlueprintPath: seeded,
				}, "", nil))
				testutil.FailErr(t, "seed path", scaffold.SetPendingBlueprintLaunchPath(t.Context(), sessionID, seeded))
				testutil.FailErr(t, "second write", writes[1](testdbfixture.BeforeWrite(database, func() {
					testutil.FailErr(t, "first write", writes[0](database))
				})))

				vars, err := scaffold.Store.GetVars(t.Context(), sessionID)
				testutil.FailErr(t, "read vars", err)
				if workflow, _, _ := runstate.ProposedWorkflow(vars); workflow != "plan" {
					t.Errorf("proposed workflow = %q, want plan", workflow)
				}
				if got := runstate.PendingBlueprintLaunchPath(vars); got != path.want {
					t.Errorf("launch path = %q, want %q", got, path.want)
				}
			})
		}
	}
}
