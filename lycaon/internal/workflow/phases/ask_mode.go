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

type askRoundKey struct{}

func withAskRound(ctx context.Context, ask bool) context.Context {
	if !ask {
		return ctx
	}
	return context.WithValue(ctx, askRoundKey{}, true)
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
	ask, _ := ctx.Value(askRoundKey{}).(bool)
	return ask
}

// askPhaseMode returns the session's effective mode, and an error when that
// mode or an Ask round may not enter target. An empty target enters no phase.
func (m *Service) askPhaseMode(ctx context.Context, run *api.WorkflowRun, manifest workflowdef.Manifest, target string, askRound bool) (api.SessionMode, error) {
	if m.ResolveEffectiveMode == nil {
		return "", store.ErrSessionModeUnavailable
	}
	authority, err := m.ResolveEffectiveMode(ctx, run.SessionID)
	if err != nil {
		return "", err
	}
	mode, err := authority.WithModeIntent(nil)
	if err != nil {
		return "", err
	}
	if askRound {
		mode = api.SessionModeAsk
	}
	if mode == api.SessionModeAsk && (runstate.IsAmbientRun(run) || target != "" && manifest.PhaseRequiresAgent(target)) {
		return mode, &askPhaseBlockedError{
			WorkflowID:  run.WorkflowID,
			Phase:       run.CurrentPhase,
			TargetPhase: target,
		}
	}
	return mode, nil
}

func askWorkflowToolError(err error, tool string) error {
	if !errors.Is(err, runstate.ErrAskWorkflowRequiresAgent) {
		return err
	}
	data := map[string]any{"tool": tool}
	var blocked *askPhaseBlockedError
	if errors.As(err, &blocked) {
		if blocked.WorkflowID != "" {
			data["workflow_id"] = blocked.WorkflowID
		}
		if blocked.Phase != "" {
			data["phase"] = blocked.Phase
		}
		if blocked.TargetPhase != "" {
			data["requested"] = blocked.TargetPhase
		}
	}
	return &toolrejection.ToolReject{Code: policycode.SessionAskModeWorkflowRequiresAgent, Data: data}
}
