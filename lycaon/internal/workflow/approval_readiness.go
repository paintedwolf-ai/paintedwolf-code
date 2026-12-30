package workflow

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"github.com/lycaon/lycaon/internal/boolexpr"
	"github.com/lycaon/lycaon/internal/conditions"
	workflowblueprintfiles "github.com/lycaon/lycaon/internal/workflow/blueprintfiles"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowgates "github.com/lycaon/lycaon/internal/workflow/gates"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// CurrentApproval evaluates the approval run's current phase asks for.
func (m *Approvals) CurrentApproval(ctx context.Context, run *api.WorkflowRun, vars map[string]any) (workflowgates.HumanApproval, error) {
	// A run that never entered an approval phase needs no manifest lookup.
	if !conditions.DotPathTruthy(vars, "human_approval.active") || !runstate.RunHasBlueprint(run) {
		return workflowgates.HumanApproval{}, nil
	}
	manifest, err := m.Resolver.ForRun(ctx, run)
	if err != nil {
		return workflowgates.HumanApproval{}, err
	}
	phase, err := manifest.CurrentPhase(run)
	if err != nil {
		return workflowgates.HumanApproval{}, err
	}
	if phase.HumanApproval == nil {
		return workflowgates.HumanApproval{}, nil
	}
	projectDir := ""
	if m.Sessions != nil {
		sess, err := m.Sessions.Get(ctx, run.SessionID)
		if err != nil {
			return workflowgates.HumanApproval{}, err
		}
		if sess != nil {
			projectDir = sess.WorkspacePath
		}
	}
	return m.evaluateApproval(ctx, run, phase, vars, projectDir)
}

// AwaitsHumanApproval reports whether run waits for a person to approve its
// blueprint as it is now.
func (m *Approvals) AwaitsHumanApproval(ctx context.Context, run *api.WorkflowRun, vars map[string]any) (bool, error) {
	approval, err := m.CurrentApproval(ctx, run, vars)
	return approval.Awaiting(), err
}

// evaluateApproval decides whether run's blueprint can be approved in phase and
// whether it was. Every caller that shows, asks for or records an approval uses
// this answer. An unreadable blueprint is an error; an absent one is not ready.
func (m *Approvals) evaluateApproval(ctx context.Context, run *api.WorkflowRun, phase workflowdef.PhaseDef, vars map[string]any, projectDir string) (workflowgates.HumanApproval, error) {
	var approval workflowgates.HumanApproval
	if m.Registry == nil {
		return approval, fmt.Errorf("workflow conditions unavailable")
	}
	content, err := workflowblueprintfiles.ResolveContent(ctx, run, projectDir, run.BlueprintPath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, fs.ErrInvalid) {
		return approval, fmt.Errorf("read blueprint: %w", err)
	}
	approval.Content = content
	if hash, ok := runstate.DotPathString(vars, "human_approval.blueprint_hash"); ok && conditions.DotPathTruthy(vars, "human_approval.issued") {
		approval.Approved = workflowdef.HumanApprovalContentMatches(hash, content)
	}

	ec := conditions.EvalContextFromRun(ctx, nil, run, vars)
	ec.Phase = phase.ID
	ec.PhaseDeclaresHumanApproval = true
	ec.ProjectID = run.ProjectID
	ec.ProjectDir = strings.TrimSpace(projectDir)
	ec.PlanContent = content
	materialized, err := m.Registry.Evaluate("blueprint_materialized", ec)
	if err != nil {
		return approval, err
	}
	readiness := strings.TrimSpace(phase.HumanApproval.Readiness)
	if readiness == "" {
		approval.Ready = materialized
		return approval, nil
	}
	node, err := m.Registry.ParseExpression(readiness)
	if err != nil {
		return approval, err
	}
	met, err := m.Registry.EvaluateExpression(node, ec)
	if err != nil {
		return approval, err
	}
	approval.Ready = materialized && met
	if approval.Ready || !materialized {
		return approval, nil
	}
	for _, condition := range boolexpr.Required(node) {
		approval.Missing = append(approval.Missing, conditions.BlueprintMissing(condition, content)...)
	}
	return approval, nil
}
