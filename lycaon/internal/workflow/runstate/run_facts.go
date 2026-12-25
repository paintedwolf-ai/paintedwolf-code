package runstate

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/conditions"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
)

// IsAmbientRun identifies an ambient root from its persisted attachment policy.
func IsAmbientRun(run *api.WorkflowRun) bool {
	if run == nil || workflowdef.RunHasParent(run) {
		return false
	}
	return strings.TrimSpace(run.AttachPolicy) == string(workflowdef.AttachPolicySessionCreate)
}

const varStartedByPerson = "started_by_person"

// SetStartedByPerson records that a person started the run.
func SetStartedByPerson(vars map[string]any) map[string]any {
	return SetHostVar(vars, varStartedByPerson, true)
}

// StartedByPerson reports whether a person started runID or the run that
// invoked it.
func StartedByPerson(ctx context.Context, runs RunsRepository, runID string) (bool, error) {
	run, err := runs.Get(ctx, runID)
	if err != nil {
		return false, err
	}
	if workflowdef.RunHasParent(run) {
		return StartedByPerson(ctx, runs, strings.TrimSpace(*run.ParentRunID))
	}
	vars, err := runs.GetScaffoldVars(ctx, runID)
	return err == nil && conditions.DotPathTruthy(vars, varStartedByPerson), err
}

const ExitReasonSupersededByWorkflowStart = "superseded_by_workflow_start"
