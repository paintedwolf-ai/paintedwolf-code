package turnguards

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/repoinfo"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/session/workflowfacts"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

func (m *Service) WorkerAdmission() workeradmission.WorkerCycleGuardDeps {
	if m == nil {
		return workeradmission.WorkerCycleGuardDeps{}
	}
	return workeradmission.WorkerCycleGuardDeps{
		Workers: m.workerQueue,
		Limits: func(ctx context.Context, sessionID string) (workflowfacts.ParallelTaskLimits, error) {
			if m.workflows == nil {
				return workflowfacts.ParallelTaskLimits{}, nil
			}
			return m.workflows.Ambient.ParallelTaskLimits(ctx, sessionID)
		},
		PendingObligations: func(ctx context.Context, sessionID string) (workflowfacts.PendingObligations, error) {
			if m.workflows == nil {
				return workflowfacts.PendingObligations{}, nil
			}
			return m.workflows.Policy.PendingObligations(ctx, sessionID)
		},
		RepoKnownEmpty: func(ctx context.Context, workspacePath string) bool {
			return repoinfo.MeasuredEmpty(ctx, m.repoProvider, workspacePath)
		},
		RosterHasFileReader: func(ctx context.Context, sess *api.Session) bool {
			var declared []string
			if m.coordinatorFrame != nil && sess != nil {
				if frame, ok, err := m.coordinatorFrame.ActiveCoordinatorTurnFrame(ctx, sess.ID); err == nil && ok {
					declared = frame.RunContext.AllowedAgents
				}
			}
			if len(declared) == 0 {
				declared = spawn.AmbientAllowedAgents()
			}
			rootCount := 0
			repoEmpty := false
			if sess != nil && strings.TrimSpace(sess.WorkspacePath) != "" {
				rootCount = 1
				repoEmpty = repoinfo.MeasuredEmpty(ctx, m.repoProvider, strings.TrimSpace(sess.WorkspacePath))
			}
			surfaceID := ""
			if m.surface != nil && sess != nil {
				surfaceID = m.surface.PromptTurnSurfaceID(sess.ID)
			}
			roster := inject.ResolveAgentRoster(surfaceID, declared, rootCount, repoEmpty, true)
			return prompts.RosterHasFileReader(roster.Effective)
		},
	}
}

func (m *Service) SetTaskIdentityResolver(resolver workeradmission.TaskIdentityResolver) {
	m.taskIdentities = resolver
}

func (m *Service) SetAskInstructionCheck(check func(context.Context, string, map[string]any) error) {
	m.checkAskInstruction = check
}

func (m *Service) observeAskWorkerWrites(ctx context.Context, sess *api.Session, tool string, args map[string]any, identity workeradmission.TaskIdentity, gc *oar.GuardContext) {
	if gc == nil || sess == nil || sess.Mode != api.SessionModeAsk {
		return
	}
	var reject *toolrejection.ToolReject
	switch tool {
	case startWorkerRow:
		reject = toolrejection.AsToolReject(workeradmission.RequireAskReadScope(identity.MutationCapable, true, identity.Scope))
		if reject != nil && identity.AgentType != "" {
			reject.Data["agent_type"] = identity.AgentType
		}
	case instructWorkerRow:
		if m.checkAskInstruction != nil {
			reject = toolrejection.AsToolReject(m.checkAskInstruction(ctx, sess.ID, args))
		}
	}
	if reject == nil || reject.Code != policycode.SessionAskModeActive {
		return
	}
	gc.Workers.AskWorkerWrites = true
	if gc.ObservationData == nil {
		gc.ObservationData = map[string]any{}
	}
	for k, v := range reject.Data {
		gc.ObservationData[k] = v
	}
	if pm, ok := reject.Data["profile_mutation_capable"].(bool); ok {
		gc.Workers.ProfileMutationCapable = pm
	}
	if sm, ok := reject.Data["scope_mode"].(string); ok {
		gc.Workers.ScopeMode = sm
	}
}
