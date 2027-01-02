package phases_test

import (
	"context"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
	workflow "github.com/lycaon/lycaon/internal/workflow"
	workflowblueprintfiles "github.com/lycaon/lycaon/internal/workflow/blueprintfiles"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate/runstatetest"
	"github.com/lycaon/lycaon/pkg/api"
)

// TerminalChildRunForTest completes a child and resumes its parent.
func TerminalChildRunForTest(ctx context.Context, t *testing.T, mgr *workflow.RunManager, childID string) {
	t.Helper()
	child, err := mgr.Store.Runs.Get(ctx, childID)
	testutil.FailErr(t, "Get child run", err)
	now := time.Now().UTC()
	child.Status = api.WorkflowRunStatusComplete
	child.CompletedAt = &now
	child.UpdatedAt = now
	if err := runstatetest.Save(ctx, mgr.Store, child); err != nil {
		testutil.FailErr(t, "Update child run", err)
	}
	if _, err := mgr.Children.ReconcileRun(ctx, child.ID); err != nil {
		testutil.FailErr(t, "ReconcileRun", err)
	}
}

func syncHumanApprovalForTest(ctx context.Context, mgr *workflow.RunManager, runID, projectDir string) (*api.WorkflowRun, error) {
	run, err := mgr.Store.Runs.Get(ctx, runID)
	if err != nil {
		return nil, err
	}
	content, _ := workflowblueprintfiles.ResolveContent(ctx, run, projectDir, run.BlueprintPath)
	return mgr.Approvals.SyncHumanApproval(ctx, runID, projectDir, workflowdef.HashBlueprintContent(content))
}
