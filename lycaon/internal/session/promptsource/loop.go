package promptsource

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/guidancedelivery"
	sessionlimits "github.com/lycaon/lycaon/internal/session/limits"
	"github.com/lycaon/lycaon/internal/session/loading"
	"github.com/lycaon/lycaon/internal/session/processcontrol"
	"github.com/lycaon/lycaon/internal/session/submissions"
	"github.com/lycaon/lycaon/internal/session/turnadmission"
	"github.com/lycaon/lycaon/internal/session/turnclock"
	"github.com/lycaon/lycaon/internal/session/turnsettlement"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/api"
)

type Grounding interface{ IsEscalated(string) bool }
type ActiveRuns interface {
	ActiveBySession(context.Context, string) (*api.WorkflowRun, error)
}
type Loop struct {
	ActiveRuns      ActiveRuns
	Admission       *turnadmission.Service
	Clocks          *turnclock.Service
	Events          *events.Publisher
	Frame           inject.CoordinatorTurnFrameSource
	Grounding       Grounding
	Guidance        *guidancedelivery.Service
	Limits          *sessionlimits.Service
	Loading         *loading.Service
	Processes       *processcontrol.Service
	Runtime         *coordinator.Runtime
	ScanInFlight    func(context.Context, string) bool
	SessionStore    Sessions
	TranscriptStore Transcript
	Settlement      *turnsettlement.Service
	State           *workeroutcomes.State
	Results         *workeroutcomes.Results
	Submissions     *submissions.Service
	Turns           *execution.Journal
	Workers         workeroutcomes.CycleLedger
	Workflow        *loopwake.WorkflowDomains
	// WorkerNames names the worker whose round a job runs.
	WorkerNames func(ctx context.Context, jobID string) (string, bool, error)
}

func (m *Loop) Build() loopwake.LoopDeps {
	return loopwake.LoopDeps{
		DetachDispatch: submissions.Detached,
		RunPrompt: func(ctx context.Context, wake loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
			// The user turn can commit while this wake waits for the same dispatch lane.
			ctx, unlock := m.Submissions.LockDispatch(ctx, wake.SessionID)
			defer unlock()
			if wake.WorkflowBackstop() {
				stopped, err := m.Turns.RetryStoppedAt(ctx, wake.SessionID)
				if err != nil {
					return nil, err
				}
				if !stopped.IsZero() && (wake.Wake == anchor.WaitTimerFired || !wake.RaisedAt.After(stopped)) {
					slog.InfoContext(ctx, "workflow wake superseded by stopped turn", "session_id", wake.SessionID, "wake", wake.Wake)
					return nil, nil
				}
			}
			slog.InfoContext(ctx, "workflow wake requesting a turn", "session_id", wake.SessionID, "wake", wake.Wake, "inform", wake.Inform)
			return m.Submissions.LoopWake(ctx, wake.SessionID)
		},
		RunWaitResume:          m.Submissions.WaitResume,
		OnRecoveredWaitFailure: m.PublishRecoveredWaitFailure,
		GetSession: func(ctx context.Context, sessionID string) (*api.Session, error) {
			return m.SessionStore.Get(ctx, sessionID)
		},
		Limits:         m.Limits.Effective,
		WorkflowSource: m.Workflow,
		QueueInform: func(ctx context.Context, sessionID string, inform anchor.ID, env anchor.Envelope) {
			m.Guidance.Emit(ctx, sessionID, inform, env)
		},
		IsCoordinatorSession: m.CoordinatorSession,
		ParentWorkerReading: func(ctx context.Context, sess *api.Session) (workeroutcomes.ParentReading, error) {
			if m == nil || sess == nil {
				return workeroutcomes.ParentReading{Known: true}, nil
			}
			if m.State != nil {
				return m.State.ReadParent(ctx, sess)
			}
			return workeroutcomes.ReadParent(ctx, workeroutcomes.ReadParentRequest{
				ProjectID:            sess.ProjectID,
				CoordinatorSessionID: sess.ID,
				Ledger:               m.Workers,
			})
		},
		WorkerCycleIdle: func(ctx context.Context, sess *api.Session, completingJobID string) (bool, error) {
			if m == nil || sess == nil {
				return true, nil
			}
			if m.State != nil {
				return m.State.WorkerCycleIdle(ctx, sess, completingJobID)
			}
			return workeroutcomes.ParentSessionWorkerCycleIdle(ctx, m.Workers, sess.ProjectID, sess.ID, completingJobID)
		},
		PublishWaitLease: m.PublishWaitLease,
		HostWakeActionable: loopwake.BuildHostWakeActionable(loopwake.HostWakeActionableDeps{
			GetMessages: func(ctx context.Context, sessionID string) ([]api.Message, error) {
				if m == nil {
					return nil, nil
				}
				return m.TranscriptStore.GetMessages(ctx, sessionID)
			},
			GetSession: func(ctx context.Context, sessionID string) (*api.Session, error) {
				if m == nil {
					return nil, nil
				}
				return m.SessionStore.Get(ctx, sessionID)
			},
			ImplementSessionState: func(ctx context.Context, sess *api.Session) surface.ImplementSessionState {
				if m == nil || sess == nil {
					return surface.ImplementSessionState{}
				}
				return m.State.ForSession(ctx, sess)
			},
			ActiveRun: func(ctx context.Context, sessionID string) (*api.WorkflowRun, error) {
				if m == nil || m.ActiveRuns == nil {
					return nil, nil
				}
				return m.ActiveRuns.ActiveBySession(ctx, sessionID)
			},
			WorkflowObligationsOpen: m.Guidance.WorkflowObligationsOpen,
			HasRequest: func(ctx context.Context, sessionID string, history []api.Message) bool {
				if m == nil || m.Loading == nil {
					return true
				}
				sess, err := m.SessionStore.Get(ctx, sessionID)
				if err != nil || sess == nil {
					return true
				}
				return m.Loading.HasRequest(ctx, sess, history)
			},
		}),
		LoopWakeSignalDeps: loopwake.LoopWakeSignalDeps{
			HostTurnBlocked:       m.Turns.HostTurnBlocked,
			HostTurnBlockedStatus: m.Turns.HostTurnBlockedStatus,
			IsEscalated:           m.Escalated,
			CoordinatorFrame:      m.Frame,
			BoardWillForceInject: func(ctx context.Context, sess *api.Session, run api.CoordinatorRunContext) bool {
				return m.Runtime.Board().BoardWillForceInject(ctx, sess, run)
			},
			HasQueuedKick: func(sessionID, kickID string) bool {
				return m.Runtime.Kicks().HasQueuedKick(sessionID, kickID)
			},
			WorkflowObligationsOpen: m.Guidance.WorkflowObligationsOpen,
			WorkerName: func(ctx context.Context, jobID string) string {
				if m == nil || m.WorkerNames == nil {
					return ""
				}
				name, ok, err := m.WorkerNames(ctx, jobID)
				if err != nil || !ok {
					return ""
				}
				return name
			},
			CompletionOwed: func(ctx context.Context, sessionID, jobID string) (bool, error) {
				if m == nil || m.Results == nil {
					return true, nil
				}
				owed, _, err := m.Results.CompletionOwed(ctx, sessionID, jobID)
				return owed, err
			},
			HostWakeOverlayPromoteDue: func(ctx context.Context, sessionID string) bool {
				if m == nil {
					return false
				}
				sess, err := m.SessionStore.Get(ctx, sessionID)
				if err != nil || sess == nil {
					return false
				}
				state := m.State.ForSession(ctx, sess)
				return len(state.PendingOverlayIDs) > 0
			},
			ScanCycleOpen: func(ctx context.Context, sessionID string) bool {
				return m != nil && m.ScanInFlight != nil && m.ScanInFlight(ctx, sessionID)
			},
			OnReadRecoveryExhausted: m.onReadRecoveryExhausted,
			OnSettlementBlocked:     m.onSettlementBlocked,
		},
		LoopProcessDeps: loopwake.LoopProcessDeps{
			ProcessRunning: m.Processes.HandlesRunning,
			ProcessState:   m.Processes.HandleState,
			ProcessSubject: m.Processes.HandleSubject,
			ProcessReport:  m.Processes.Report,
			ObserveProcess: m.Processes.Observe,
			DropPendingKicksForBatchSeq: func(sessionID string, batchSeq int) {
				m.Runtime.Kicks().DropPendingKicksForBatchSeq(sessionID, batchSeq)
			},
			DropPendingKicksBeforeBatchSeq: func(sessionID string, liveSeq int) {
				m.Runtime.Kicks().DropPendingKicksBeforeBatchSeq(sessionID, liveSeq)
			},
			OnLoopQuiescent: func(ctx context.Context, sessionID string) {
				if err := m.Settlement.SettlePending(ctx, sessionID); err != nil {
					slog.ErrorContext(ctx, "settle deferred user turn", "session_id", sessionID, "error", err)
				}
				m.Admission.RoundEnd(ctx, sessionID)
			},
		},
	}
}
func (m *Loop) onReadRecoveryExhausted(ctx context.Context, sessionID string, cause error) {
	notice := "Coordinator state recovery failed after bounded retries; retry when storage is available."
	slog.ErrorContext(ctx, "coordinator read recovery exhausted", "session_id", sessionID, "error", cause)
	if m != nil && m.Settlement != nil {
		if err := m.Settlement.SettleBlocked(ctx, sessionID, api.SessionIdleDispositionTurnError, "COORDINATOR_STATE_READ_UNKNOWN", notice); err != nil {
			slog.ErrorContext(ctx, "settle read-recovery exhaustion", "session_id", sessionID, "error", err)
		}
	}
	if m != nil && m.Admission != nil {
		m.Admission.RoundEnd(ctx, sessionID)
	}
}

func (m *Loop) onSettlementBlocked(ctx context.Context, sessionID, reason string) {
	notice := "Coordinator paused because required work remains open after bounded continuation attempts."
	slog.WarnContext(ctx, "coordinator settlement continuation exhausted", "session_id", sessionID, "reason", reason)
	if m != nil && m.Settlement != nil {
		if err := m.Settlement.SettleBlocked(ctx, sessionID, api.SessionIdleDispositionCompleted, "COORDINATOR_CONTINUATION_EXHAUSTED", notice); err != nil {
			slog.ErrorContext(ctx, "settle bounded continuation exhaustion", "session_id", sessionID, "error", err)
		}
	}
	if m != nil && m.Admission != nil {
		m.Admission.RoundEnd(ctx, sessionID)
	}
}

func (m *Loop) Escalated(sessionID string) bool {
	if m == nil || m.Grounding == nil {
		return false
	}
	return m.Grounding.IsEscalated(sessionID)
}
func (m *Loop) PublishWaitLease(ctx context.Context, sessionID string, lease loopwake.WaitLease) {
	if m == nil {
		return
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || strings.TrimSpace(lease.ActivityID) == "" {
		return
	}
	// Terminal events outlive the turn that armed them.
	ctx = context.WithoutCancel(ctx)
	m.Clocks.Lease(ctx, sessionID, lease.ActivityID, lease.Active)
	if m.Events == nil {
		return
	}
	sess, err := m.SessionStore.Get(ctx, sessionID)
	if err != nil || sess == nil {
		return
	}
	status := api.ActivityStatusDone
	if lease.Active {
		status = api.ActivityStatusActive
	}
	triggers := make([]string, 0, len(lease.Triggers))
	for _, trigger := range lease.Triggers {
		triggers = append(triggers, string(trigger))
	}
	m.Events.PublishActivity(ctx, strings.TrimSpace(sess.ProjectID), sessionID, api.ActivityEvent{
		ActivityID:   lease.ActivityID,
		SessionID:    sessionID,
		Kind:         api.ActivityKindAwaitingWake,
		Status:       status,
		StartedAt:    lease.StartedAt,
		ToolName:     lease.Tool,
		ToolCallID:   lease.ToolCallID,
		WaitTriggers: triggers,
		WaitHandles:  lease.Handles,
		WaitDelivery: lease.Delivery,
	})
}

func (m *Loop) CoordinatorSession(_ context.Context, sess *api.Session) bool {
	return surface.IsCoordinatorSession(sess)
}

func (m *Loop) PublishRecoveredWaitFailure(ctx context.Context, failure loopwake.RecoveredWaitFailure) error {
	if m == nil || m.Events == nil {
		return nil
	}
	projectID := strings.TrimSpace(failure.ProjectID)
	if projectID == "" {
		if m.SessionStore == nil {
			return fmt.Errorf("recovered wait failure for session %q missing project scope", failure.SessionID)
		}
		sess, err := m.SessionStore.Get(ctx, failure.SessionID)
		if err != nil {
			return fmt.Errorf("resolve project scope for recovered wait failure session %q: %w", failure.SessionID, err)
		}
		if sess == nil || strings.TrimSpace(sess.ProjectID) == "" {
			return fmt.Errorf("recovered wait failure for session %q has empty project scope", failure.SessionID)
		}
		projectID = strings.TrimSpace(sess.ProjectID)
	}
	return m.Events.PublishSessionHostErrorErr(ctx, projectID, failure.SessionID, api.SessionHostError{
		Title:   "Worker state unavailable",
		Message: failure.Condition.Report,
		Tier:    api.NoticeTierNonCatastrophic,
		Scope:   api.NoticeScopeSession,
	})
}
