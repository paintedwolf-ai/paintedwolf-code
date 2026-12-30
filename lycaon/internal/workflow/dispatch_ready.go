package workflow

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// DispatchReadyRunLookup reads the active workflow run and scaffold state for a session.
type DispatchReadyRunLookup interface {
	ActiveBySession(ctx context.Context, sessionID string) (*api.WorkflowRun, error)
	GetScaffoldVars(ctx context.Context, runID string) (map[string]any, error)
}

// RegistryWorkflowReadyChecker uses conditions.ConditionRegistry for implement_workflow_ready.
type RegistryWorkflowReadyChecker struct {
	Registry *conditions.ConditionRegistry
	Sessions SessionLookup
	Runs     DispatchReadyRunLookup
}

// ImplementWorkflowReady evaluates implement handoff readiness for blueprintPath.
// A session, run or variables that cannot be read are an error, never readiness.
func (c RegistryWorkflowReadyChecker) ImplementWorkflowReady(ctx context.Context, sessionID, blueprintPath string) (bool, error) {
	if c.Registry == nil {
		return false, nil
	}
	var sess *api.Session
	if c.Sessions != nil && sessionID != "" {
		var err error
		if sess, err = c.Sessions.Get(ctx, sessionID); err != nil && !errors.Is(err, store.ErrSessionNotFound) {
			return false, runstate.Unread("session of workflow", err)
		}
	}
	var run *api.WorkflowRun
	var vars map[string]any
	if c.Runs != nil && sessionID != "" {
		var err error
		if run, err = c.Runs.ActiveBySession(ctx, sessionID); err != nil {
			return false, runstate.Unread("active workflow run", err)
		}
		if run != nil {
			if vars, err = c.Runs.GetScaffoldVars(ctx, run.ID); err != nil {
				return false, runstate.Unread("variables of workflow run", err)
			}
		}
	}
	if sess != nil && sess.Posture != api.SessionPostureSpec && (run == nil || run.BlueprintPath != blueprintPath) {
		return true, nil
	}
	if run == nil {
		run = &api.WorkflowRun{SessionID: sessionID, BlueprintPath: blueprintPath}
	}
	ec := conditions.EvalContextFromRun(ctx, sess, run, vars)
	if ec.BlueprintPath == "" {
		ec.BlueprintPath = blueprintPath
	}
	return c.Registry.Evaluate("implement_workflow_ready", ec)
}
