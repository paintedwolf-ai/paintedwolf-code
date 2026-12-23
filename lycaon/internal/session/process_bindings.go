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
		if reason := bgprocess.TerminationReasonFromContext(ctx, ""); reason == bgprocess.TerminationStoppedByUser {
			return reg.Lifecycle.StopTurnProcesses(ctx, id, reason)
		}
		return reg.Lifecycle.DisposeAwaitedSession(ctx, id, bgprocess.TerminationReasonFromContext(ctx, bgprocess.TerminationStoppedByUser))
	})
	_ = m.Resources.RegisterDisposal("background-processes", 20, func(ctx context.Context, id string) error {
		return reg.Lifecycle.DisposeSession(ctx, id, bgprocess.TerminationReasonFromContext(ctx, bgprocess.TerminationChatDeleted))
	})
}
