package lifecycle_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/blueprintfile"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A chat launched from a plan has no run while the plan waits for its first
// message, so nothing but the start record names the plan.
func TestWaitingPlanSurvivesAFailedStartAndAMove(t *testing.T) {
	const sessionID = "sess-1"
	request := api.StartWorkflowRunRequest{WorkflowID: "plan", WorkflowVersion: "1.0.1", Request: "Arrange the workspace"}
	for name, disturb := range map[string]func(*testing.T, func() error, func() error){
		"start fails while it commits": func(t *testing.T, start, _ func() error) {
			if err := start(); err == nil {
				t.Fatal("start committed without its receipt")
			}
		},
		"plan is renamed": func(t *testing.T, _, move func() error) {
			testutil.FailErr(t, "rename waiting plan", move())
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			mgr, st, plans, _ := testManagerWithRegistry(t)
			waiting, err := mgr.Blueprints.Creator.CreateBlueprint(ctx, testdbseed.DefaultProjectID, blueprintfile.PlaceholderTitle, "", "plan")
			testutil.FailErr(t, "create waiting plan", err)
			testutil.FailErr(t, "store waiting plan", mgr.Blueprints.Scaffold.SetPendingBlueprintLaunchPath(ctx, sessionID, waiting))

			_, err = st.DB().ExecContext(ctx, `CREATE TRIGGER reject_receipt BEFORE INSERT ON workflow_start_operations BEGIN SELECT RAISE(ABORT, 'fixture receipt failure'); END`)
			testutil.FailErr(t, "reject start receipts", err)
			disturb(t, func() error {
				_, err := mgr.Starts.StartHuman(ctx, sessionID, request)
				return err
			}, func() error {
				_, err := mgr.Blueprints.Creator.RetargetToTitle(ctx, testdbseed.DefaultProjectID, waiting, "Workspace layout")
				return err
			})
			_, err = st.DB().ExecContext(ctx, `DROP TRIGGER reject_receipt`)
			testutil.FailErr(t, "accept start receipts", err)

			run, err := mgr.Starts.StartHuman(ctx, sessionID, request)
			testutil.FailErr(t, "start", err)
			kept, _, err := plans.List(ctx, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "list plans", err)
			if len(kept) != 1 || kept[0].Path != run.BlueprintPath || blueprint.IsProvisionalPath(run.BlueprintPath) {
				t.Fatalf("run uses %q, plans = %+v, want only the waiting one", run.BlueprintPath, kept)
			}
			if path, err := mgr.Blueprints.Scaffold.PendingBlueprintLaunchPath(ctx, sessionID); err != nil || path != "" {
				t.Fatalf("waiting plan after the start = %q, err = %v", path, err)
			}
		})
	}
}

func TestStartLeavesPlansAloneWhenItsStartRecordFails(t *testing.T) {
	const sessionID = "sess-1"
	for failure, reading := range map[string]bool{"reading": true, "storing": false} {
		t.Run(failure, func(t *testing.T) {
			ctx := t.Context()
			mgr, st, plans, _ := testManagerWithRegistry(t)
			waiting, err := mgr.Blueprints.Creator.CreateBlueprint(ctx, testdbseed.DefaultProjectID, "Workspace layout", "", "plan")
			testutil.FailErr(t, "create waiting plan", err)
			testutil.FailErr(t, "store waiting plan", mgr.Blueprints.Scaffold.SetPendingBlueprintLaunchPath(ctx, sessionID, waiting))

			restore := testdbfixture.RejectScaffoldChange(t, st.DB(), reading)
			if run, err := startRun(ctx, mgr, sessionID, "plan", "1.0.1"); err == nil {
				t.Fatalf("start hid the failure: %+v", run)
			}
			restore()
			if active, err := mgr.Store.Runs.ActiveBySession(ctx, sessionID); err != nil || active != nil {
				t.Fatalf("run after the failed start = %+v, err = %v", active, err)
			}
			run, err := startRun(ctx, mgr, sessionID, "plan", "1.0.1")
			testutil.FailErr(t, "start again", err)
			kept, _, err := plans.List(ctx, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "list plans", err)
			if len(kept) != 1 || run.BlueprintPath != waiting {
				t.Fatalf("run uses %q, plans = %+v, want only %q", run.BlueprintPath, kept, waiting)
			}
		})
	}
}
