package workflow

import (
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/testutil"
	workflowpersistence "github.com/lycaon/lycaon/internal/workflow/persistence"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
)

// The chat's proposal and waiting plan end with the start or exit that ends
// them: gone when it commits, both still there when it does not.
func TestStartRecordEndsWithTheChangeThatEndsIt(t *testing.T) {
	const waiting = "blueprints/waiting.md"
	for name, end := range map[string]func(*testing.T, orderHarness) error{
		"start": func(t *testing.T, h orderHarness) error {
			_, err := h.runs.Starts.ActivateStart(t.Context(), uuid.NewString(), "digest", nil, h.run("run-start"),
				runstate.StartMutation{ClearsProposal: true, ClearsWaitingPlan: true})
			return err
		},
		"exit": func(t *testing.T, h orderHarness) error {
			active, err := h.runs.Runs.ActiveBySession(t.Context(), h.session.ID)
			testutil.FailErr(t, "read active run", err)
			_, err = h.runs.Commands.CancelActiveTree(t.Context(), active, runstate.TreeExit{Reason: "user exited", ClearsStartState: true})
			return err
		},
		"exit of a child run": func(t *testing.T, h orderHarness) error {
			active, err := h.runs.Runs.ActiveBySession(t.Context(), h.session.ID)
			testutil.FailErr(t, "read active run", err)
			return h.runs.Commands.CommitCommand(t.Context(), active, runstate.CommandMutation{
				OperationID: uuid.NewString(), Kind: "cancel", InputDigest: "digest", ClearsStartState: true,
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newOrderHarness(t)
			scaffold := workflowpersistence.NewSessionScaffoldSQLStore(h.db)
			if name != "start" {
				_, err := h.runs.Starts.ActivateStart(t.Context(), uuid.NewString(), "digest", nil, h.run("run-active"), runstate.StartMutation{})
				testutil.FailErr(t, "start run", err)
			}
			testutil.FailErr(t, "store start record", scaffold.ChangeVars(t.Context(), h.session.ID, func(vars map[string]any) map[string]any {
				return runstate.SetPendingBlueprintLaunchPath(runstate.SetWorkflowStartProposal(vars, "plan", "1.0.1", ""), waiting)
			}))
			requireRecord := func(kept bool) {
				t.Helper()
				vars, err := scaffold.GetVars(t.Context(), h.session.ID)
				testutil.FailErr(t, "read start record", err)
				_, _, proposed := runstate.ProposedWorkflow(vars)
				if path := runstate.PendingBlueprintLaunchPath(vars); proposed != kept || (path == waiting) != kept {
					t.Fatalf("proposed = %t, waiting plan = %q, want kept = %t", proposed, path, kept)
				}
			}

			_, err := h.db.ExecContext(t.Context(), `CREATE TRIGGER reject_event BEFORE INSERT ON event_outbox BEGIN SELECT RAISE(ABORT, 'fixture event failure'); END`)
			testutil.FailErr(t, "reject events", err)
			if err := end(t, h); err == nil {
				t.Fatal("change committed without its event")
			}
			requireRecord(true)

			_, err = h.db.ExecContext(t.Context(), `DROP TRIGGER reject_event`)
			testutil.FailErr(t, "accept events", err)
			testutil.FailErr(t, "repeat change", end(t, h))
			requireRecord(false)
		})
	}
}
