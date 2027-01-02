package session

import (
	"context"

	"github.com/lycaon/lycaon/internal/bgprocess"
)

func (m *Host) SetBackgroundRegistry(reg *bgprocess.Registry) {
	m.Processes.Background = reg
	m.Runner.Execution.SetProcesses(reg)
	m.Chats.Protection.SetJobs(reg)
	m.Chats.SetProcesses(reg)
	m.ProjectControl.SetProcesses(reg)
	_ = m.Resources.RegisterCleanup("awaited-processes", 20, func(ctx context.Context, id string) error {
		reason := bgprocess.TerminationReasonFromContext(ctx, bgprocess.TerminationStopped)
		if reason == bgprocess.TerminationStoppedByUser {
			return reg.Lifecycle.StopTurnProcesses(ctx, id, reason)
		}
		return reg.Lifecycle.DisposeAwaitedSession(ctx, id, reason)
	})
	_ = m.Resources.RegisterDisposal("background-processes", 20, func(ctx context.Context, id string) error {
		return reg.Lifecycle.DrainSession(ctx, id, bgprocess.TerminationReasonFromContext(ctx, bgprocess.TerminationChatDeleted))
	})
}
