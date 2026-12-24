package inputs

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowpersistence "github.com/lycaon/lycaon/internal/workflow/persistence"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
)

func TestScaffoldWritersKeepEachOthersChanges(t *testing.T) {
	const (
		sessionID = "chat"
		seeded    = "plans/seeded.md"
		launch    = "plans/launch.md"
		moved     = "plans/moved.md"
	)
	propose := func(m *Scaffold) error {
		return m.NoteWorkflowStartProposal(t.Context(), sessionID, "plan", "1.0.1")
	}
	pathWriters := map[string]struct {
		write func(*Scaffold) error
		want  string
	}{
		"set": {want: launch, write: func(m *Scaffold) error {
			return m.SetPendingBlueprintLaunchPath(t.Context(), sessionID, launch)
		}},
		"take": {want: "", write: func(m *Scaffold) error {
			m.TakePendingBlueprintLaunchPath(t.Context(), sessionID)
			return nil
		}},
		"rebind": {want: moved, write: func(m *Scaffold) error {
			m.RebindPendingLaunchPath(t.Context(), sessionID, seeded, moved)
			return nil
		}},
	}
	for name, path := range pathWriters {
		orders := map[string][2]func(*Scaffold) error{
			"proposal before " + name: {propose, path.write},
			name + " before proposal": {path.write, propose},
		}
		for order, writes := range orders {
			t.Run(order, func(t *testing.T) {
				database := testdbfixture.Open(t, "scaffold.db")
				testdbseed.InsertSession(t, database, sessionID, testdbseed.DefaultProjectID)
				scaffold := &Scaffold{Store: workflowpersistence.NewSessionScaffoldSQLStore(database)}
				testutil.FailErr(t, "seed path", scaffold.SetPendingBlueprintLaunchPath(t.Context(), sessionID, seeded))
				contended := &Scaffold{Store: workflowpersistence.NewSessionScaffoldSQLStore(testdbfixture.BeforeWrite(database, func() {
					testutil.FailErr(t, "first write", writes[0](scaffold))
				}))}
				testutil.FailErr(t, "second write", writes[1](contended))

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
