package turnguards

import (
	"context"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/toolfeedback"

	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/pkg/api"
)

func (m *Service) HasComposeDraft(ctx context.Context, sess *api.Session) bool {
	if m == nil || m.coordinatorFrame == nil || sess == nil {
		return false
	}
	frame, err := m.coordinatorFrame.BuildCoordinatorTurnFrame(ctx, sess.ID, sess)
	if err != nil {
		return false
	}
	return frame.RunContext.HasComposeDraft
}

func (m *Service) PolicyDependencies() toolpolicy.EngineDeps {
	posturesFn := func(ctx context.Context, sess *api.Session) (toolpolicy.PostureRegistry, error) {
		reg, err := m.Profiles.EffectivePostures(ctx, sess)
		if err != nil {
			return nil, err
		}
		if reg == nil {
			return nil, nil
		}
		return reg, nil
	}
	var projectChat func(context.Context, *api.Session) bool
	if pc, ok := m.Workspace.(interface {
		BelongsToProject(context.Context, *api.Session) bool
	}); ok {
		projectChat = pc.BelongsToProject
	}
	var workspaceRoots func(context.Context, *api.Session) ([]projectroot.RootRef, error)
	if wr, ok := m.Workspace.(interface {
		Roots(context.Context, *api.Session) ([]projectroot.RootRef, error)
	}); ok {
		workspaceRoots = wr.Roots
	}
	return toolpolicy.EngineDeps{
		ToolLister:       m.toolLister,
		PythonSource:     m.PythonSource,
		Rules:            m.rules,
		Workflows:        m.policyWorkflows(),
		Postures:         posturesFn,
		ToolAccess:       m.Profiles.ResolveToolAccess,
		RejectFormatter:  m.toolRejectFormatter,
		BlockPlane:       &toolfeedback.BlockPlane{Pipeline: m.ToolPolicy.Pipeline, Renderer: m.Feedback.Renderer()},
		PreInvoke: m.BeforeInvoke,
		ProjectRootCount: func(ctx context.Context, sess *api.Session) int {
			n, err := m.Workspace.RootCount(ctx, sess)
			if err != nil {
				return 0
			}
			return n
		},
		ProjectChat:      projectChat,
		OverlayRootPaths: m.Workspace.SettingsRoots,
		WorkspaceRoots:   workspaceRoots,
	}
}

func (m *Service) BeforeInvoke(_ context.Context, sess *api.Session, toolName string, args map[string]any) error {
	if m == nil || sess == nil {
		return nil
	}
	if m.profileRuntimeRules != nil {
		if err := m.profileRuntimeRules.EvaluateCoordinator(sess, toolName, args, m.Rejects); err != nil {
			return err
		}
	}
	return nil
}

func (m *Service) policyWorkflows() toolpolicy.WorkflowSource {
	if m.workflows == nil || m.workflows.Policy == nil {
		return nil
	}
	return m.workflows.Policy.PolicySnapshot
}
