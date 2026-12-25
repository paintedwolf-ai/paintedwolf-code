package turnadmission

import (
	"context"
	"errors"
	"log/slog"

	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/promptstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// RunLocked runs a prompt in the turn it was taken for. A stop that began since
// then refuses it.
func (m *Service) RunLocked(ctx context.Context, turn lifecycle.Turn, id string, in promptinput.Input, lock *promptstate.Lock) (*promptresult.Result, error) {
	if !m.Gate.MayDrain(turn) {
		lock.Unlock()
		return nil, lifecycle.ErrStopping
	}
	if err := m.Workspace.CheckReady(ctx, id); err != nil {
		lock.Unlock()
		return nil, err
	}
	return m.runTurnAndDrain(ctx, id, in, lock, turn)
}

func (m *Service) runTurnAndDrain(ctx context.Context, id string, in promptinput.Input, lock *promptstate.Lock, turn lifecycle.Turn) (*promptresult.Result, error) {
	resp, err := func() (*promptresult.Result, error) {
		defer lock.Unlock()
		return m.Runner.Run(ctx, id, in)
	}()
	if !m.Gate.MayDrain(turn) && lifecycle.CancellationSource(err) == api.TurnCancellationSourceHost && !errors.Is(err, lifecycle.ErrStopping) {
		err = lifecycle.Interruption{Source: api.TurnCancellationSourceUser, Cause: err}
	}
	LogTurnFailure(ctx, id, err)
	err = m.Turns.ReportFailure(ctx, id, err)
	if m.Gate.MayDrain(turn) {
		if drainErr := m.Settlement.Drain(ctx, id); drainErr != nil {
			err = errors.Join(err, drainErr)
		}
		m.MaybePromote(ctx, id)
	}
	// Drain a Send reserved after the loop's final boundary check.
	if m.queue != nil && m.queue.Snapshot(id).Sending {
		if drainErr := m.Submissions.DrainPromptSubmissions(context.WithoutCancel(ctx), id); drainErr != nil {
			err = errors.Join(err, drainErr)
		}
	}
	return resp, err
}

func LogTurnFailure(ctx context.Context, sessionID string, err error) {
	if err == nil || lifecycle.CancellationSource(err) != "" {
		return
	}
	slog.ErrorContext(ctx, "coordinator turn failed", "session_id", sessionID, "err", err)
}

func (m *Service) RoundComplete(ctx context.Context, sessionID string) bool {
	return m.roundReady(ctx, sessionID, func(cycles Cycles) bool {
		return cycles.WorkerCycleIsIdle(ctx, sessionID)
	})
}

// RoundAdmitsResumedTurn reports whether an already-begun turn may run now
// because the worker round is idle or waits on the coordinator to answer it.
func (m *Service) RoundAdmitsResumedTurn(ctx context.Context, sessionID string) bool {
	return m.roundReady(ctx, sessionID, func(cycles Cycles) bool {
		return cycles.WorkerCycleAdmitsTurn(ctx, sessionID)
	})
}

func (m *Service) roundReady(ctx context.Context, sessionID string, check func(Cycles) bool) bool {
	if m == nil {
		return true
	}
	nudges, cycles := m.nudges, m.cycles
	if nudges == nil || cycles == nil {
		return true
	}
	if nudges.HasPendingLoopWakes(sessionID) && !m.Turns.HostTurnBlocked(ctx, sessionID) {
		return false
	}
	return check(cycles)
}
