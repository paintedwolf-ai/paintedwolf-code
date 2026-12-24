package blueprints_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/blueprintfile"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowpersistence "github.com/lycaon/lycaon/internal/workflow/persistence"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestStartLeavesPlansAloneWhenTheWaitingPlanCannotBeTaken(t *testing.T) {
	for failure, reading := range map[string]bool{"reading": true, "storing": false} {
		t.Run(failure, func(t *testing.T) {
			ctx := t.Context()
			manager, _, plans, _ := testManagerWithRegistry(t)
			database := testdbfixture.Open(t, "scaffold.db")
			testdbseed.InsertSession(t, database, "sess-1", testdbseed.DefaultProjectID)
			manager.Blueprints.Scaffold.Store = workflowpersistence.NewSessionScaffoldSQLStore(database)
			waiting, err := manager.Blueprints.Creator.CreateBlueprint(ctx, testdbseed.DefaultProjectID, blueprintfile.PlaceholderTitle, "", "plan")
			testutil.FailErr(t, "create waiting plan", err)
			testutil.FailErr(t, "store waiting plan", manager.Blueprints.Scaffold.SetPendingBlueprintLaunchPath(ctx, "sess-1", waiting))
			start := func() (string, error) {
				return manager.Blueprints.ResolvePlanForStart(ctx, api.StartWorkflowRunRequest{Request: "Arrange the workspace"}, testdbseed.DefaultProjectID, "", "plan", "sess-1", "")
			}

			restore := testdbfixture.RejectScaffoldChange(t, database, reading)
			if path, err := start(); err == nil || path != "" {
				t.Fatalf("start took plan %q, err = %v", path, err)
			}
			restore()
			kept, _, err := plans.List(ctx, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "list plans", err)
			if len(kept) != 1 || kept[0].Path != waiting {
				t.Fatalf("plans after the failed start = %+v, want only %q", kept, waiting)
			}

			started, err := start()
			testutil.FailErr(t, "start again", err)
			kept, _, err = plans.List(ctx, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "list plans", err)
			if len(kept) != 1 || kept[0].Path != started || blueprint.IsProvisionalPath(started) {
				t.Fatalf("plans after the start = %+v, want the waiting one at %q", kept, started)
			}
		})
	}
}
