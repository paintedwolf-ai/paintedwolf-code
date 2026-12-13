package session

import (
	"context"

	"github.com/lycaon/lycaon/internal/session/contextpreparation"
	"github.com/lycaon/lycaon/pkg/api"
)

func newContextPreparation(host *Host) *contextpreparation.Service {
	return contextpreparation.New(func(ctx context.Context, target contextpreparation.Target) (contextpreparation.Candidate, error) {
		if target.Home {
			return host.Coordinator.BuildNewChatPreparation(ctx, target.Project, api.HomeStartChoices{Mode: &target.Mode, ProviderID: target.Provider, Model: target.Model})
		}
		id := target.Session
		state, err := host.Runner.SubmissionState.SessionState(ctx, id)
		if err != nil || state.PromptPending || state.Status != api.SessionStatusIdle {
			return contextpreparation.Candidate{}, err
		}
		return host.Coordinator.BuildPreparation(ctx, id)
	})
}

// FocusHomePreparation selects the prospective new-chat surface for idle native work.
func (m *Host) FocusHomePreparation(ctx context.Context, choices api.HomeStartChoices) {
	if m != nil {
		m.ContextPreparation.HoldHome(ctx, choices)
	}
}
