package runtime

import (
	"context"

	"github.com/lycaon/lycaon/internal/hostctx"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func (m *SessionPolicy) activeRunForPolicy(ctx context.Context, id string) (*api.WorkflowRun, error) {
	run, err := m.Runs.ActiveBySession(ctx, id)
	if err != nil {
		return nil, runstate.Unread("active workflow run", err)
	}
	return RunUnderMode(ctx, id, run, m.ResolveEffectiveMode)
}

// RunUnderMode returns a session's active run, or nil when it is an ambient run
// and the session is in Ask mode, where it governs nothing. resolve reads the
// mode when the current round has not already fixed it.
func RunUnderMode(ctx context.Context, sessionID string, run *api.WorkflowRun, resolve func(context.Context, string) (store.RootAuthority, error)) (*api.WorkflowRun, error) {
	if !runstate.IsAmbientRun(run) {
		return run, nil
	}
	mode, err := roundOrSessionMode(ctx, sessionID, resolve)
	if err != nil {
		return nil, runstate.Unread("chat mode", err)
	}
	if mode == api.SessionModeAsk {
		return nil, nil
	}
	return run, nil
}

func (m *SessionPolicy) sessionMode(ctx context.Context, id string) (api.SessionMode, error) {
	return roundOrSessionMode(ctx, id, m.ResolveEffectiveMode)
}

func roundOrSessionMode(ctx context.Context, id string, resolve func(context.Context, string) (store.RootAuthority, error)) (api.SessionMode, error) {
	if mode, ok := hostctx.RoundMode(ctx, id); ok {
		return mode, nil
	}
	if resolve == nil {
		return "", store.ErrSessionModeUnavailable
	}
	mode, err := resolve(ctx, id)
	if err != nil {
		return "", err
	}
	return mode.WithModeIntent(nil)
}
