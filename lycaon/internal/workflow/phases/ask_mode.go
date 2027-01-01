package phases

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/toolrejection"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func withAskRound(ctx context.Context, ask bool) context.Context {
	return runstate.WithAskRound(ctx, ask)
}

type askPhaseBlockedError struct {
	WorkflowID  string
	Phase       string
	TargetPhase string
}

func (e *askPhaseBlockedError) Error() string {
	return runstate.ErrAskWorkflowRequiresAgent.Error()
}

func (e *askPhaseBlockedError) Unwrap() error {
	return runstate.ErrAskWorkflowRequiresAgent
}

func inAskRound(ctx context.Context) bool {
	return runstate.InAskRound(ctx)
}

// checkAskPhase refuses a target the session's mode or an Ask round may not
// enter. An empty target enters no phase.
func (m *Service) checkAskPhase(ctx context.Context, run *api.WorkflowRun, manifest workflowdef.Manifest, target string, askRound bool) error {
	if m.ResolveEffectiveMode == nil {
		return store.ErrSessionModeUnavailable
	}
	authority, err := m.ResolveEffectiveMode(ctx, run.SessionID)
	if err != nil {
		return err
	}
	mode, err := authority.WithModeIntent(nil)
	if err != nil {
		return err
	}
	if (askRound || mode == api.SessionModeAsk) && (runstate.IsAmbientRun(run) || target != "" && manifest.PhaseRequiresAgent(target)) {
		return &askPhaseBlockedError{
			WorkflowID:  run.WorkflowID,
			Phase:       run.CurrentPhase,
			TargetPhase: target,
		}
	}
	return nil
}

// askPhaseRefusal states that a phase needs more than Ask mode allows.
func askPhaseRefusal(err error, data map[string]any) error {
	if blocked, ok := errors.AsType[*askPhaseBlockedError](err); ok {
		if blocked.WorkflowID != "" {
			data["workflow_id"] = blocked.WorkflowID
		}
		if blocked.TargetPhase != "" {
			data["requested"] = blocked.TargetPhase
		}
	}
	return &toolrejection.ToolReject{Code: policycode.SessionAskModeWorkflowRequiresAgent, Data: data}
}
