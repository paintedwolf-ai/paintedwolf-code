// Package planapproval approves plans in tests the way a person does.
package planapproval

import (
	"context"

	workflowblueprintfiles "github.com/lycaon/lycaon/internal/workflow/blueprintfiles"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
)

// Approver records a person's approval of a plan.
type Approver interface {
	ApprovePlan(ctx context.Context, projectID, blueprintPath, projectDir, runID string, expectedRevision int64, expectedDigest string) (*api.WorkflowRun, error)
}

// Runs reads workflow runs.
type Runs interface {
	Get(ctx context.Context, runID string) (*api.WorkflowRun, error)
}

// AsShown approves the run's plan with the text its file holds now.
func AsShown(ctx context.Context, approver Approver, runs Runs, runID, projectDir string) (*api.WorkflowRun, error) {
	run, err := runs.Get(ctx, runID)
	if err != nil {
		return nil, err
	}
	content, err := workflowblueprintfiles.ReadBlueprintFile(projectDir, run.BlueprintPath)
	if err != nil {
		return nil, err
	}
	return approver.ApprovePlan(ctx, run.ProjectID, run.BlueprintPath, projectDir, run.ID, run.Revision, workflowdef.HashBlueprintContent(content))
}
