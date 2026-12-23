package promptloop

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/pkg/api"
)

type activityLease struct {
	mu              sync.Mutex
	event           api.ActivityEvent
	publish         func(api.ActivityEvent)
	lastProgress    time.Time
	activeMonitorID uint64
	activeStateSeq  uint64
	finished        bool
}

func activityCallRole(role observability.CallRole) api.ActivityCallRole {
	switch role {
	case observability.CallRoleCoordinator:
		return api.ActivityCallRoleCoordinator
	case observability.CallRoleWorker:
		return api.ActivityCallRoleWorker
	case observability.CallRoleUtility:
		return api.ActivityCallRoleUtility
	case observability.CallRoleTool:
		return api.ActivityCallRoleTool
	case observability.CallRoleBackground:
		return api.ActivityCallRoleBackground
	default:
		return ""
	}
}

func mapPrepPhaseToLocalPhase(phase string) api.ActivityLocalPhase {
	switch strings.TrimSpace(phase) {
	case "turn_preparation":
		return api.ActivityLocalPhaseTurnPreparation
	case "message_assembly", "assembly_turn_frame", "assembly_board", "assembly_system_prefix",
		"assembly_pre_history_injects", "assembly_policy_chain", "assembly_tail_injects":
		return api.ActivityLocalPhaseMessageAssembly
	case "tool_projection", "reader_projection":
		return api.ActivityLocalPhaseToolProjection
	case "policy_binding", "policy_binding_prepare", "policy_scope_resolve",
		"policy_index_wait", "policy_index_build":
		return api.ActivityLocalPhasePolicyBinding
	case "history_read":
		return api.ActivityLocalPhaseHistoryRead
	case "history_fit", "history_fit_request", "history_budget_measure":
		return api.ActivityLocalPhaseHistoryFit
	case "outbound_gate", "dispatch_admission", "outbound_screen":
		return api.ActivityLocalPhaseOutboundGate
	case "credential_wait", "evidence_wait", "credential_publication_wait", "credential_step":
		return api.ActivityLocalPhaseCredentialWait
	default:
		return api.ActivityLocalPhaseStalled
	}
}

// beginActivity opens one host-observed activity lease.
func (l *turnProjection) beginActivity(
	ctx context.Context,
	sess *api.Session,
	sessionID string,
	kind api.ActivityKind,
	toolName string,
	toolCallID string,
) *activityLease {
	if l == nil || l.Deps.Events == nil || sess == nil || strings.TrimSpace(sessionID) == "" {
		return &activityLease{}
	}
	id := observability.CallIdentityFromContext(ctx)
	event := api.ActivityEvent{
		ActivityID: uuid.NewString(),
		SessionID:  strings.TrimSpace(sessionID),
		Kind:       kind,
		Status:     api.ActivityStatusActive,
		StartedAt:  time.Now().UTC(),
		ToolName:   strings.TrimSpace(toolName),
		ToolCallID: strings.TrimSpace(toolCallID),
		TurnID:     strings.TrimSpace(id.TurnID),
		AttemptID:  strings.TrimSpace(id.AttemptID),
		CallID:     strings.TrimSpace(id.CallID),
		Role:       activityCallRole(id.Role),
	}
	if kind == api.ActivityKindPreparingContext {
		event.LocalPhase = api.ActivityLocalPhaseTurnPreparation
	}
	l.Deps.Events.PublishActivity(ctx, sessionProjectKey(sess), event.SessionID, event)
	return &activityLease{event: event, publish: func(update api.ActivityEvent) {
		l.Deps.Events.PublishActivity(context.WithoutCancel(ctx), sessionProjectKey(sess), event.SessionID, update)
	}}
}

// advanceMonitor moves the lease to a newer foreground preparation monitor
// generation, rejecting any delayed callbacks from superseded monitors.
func (a *activityLease) advanceMonitor(monitorID uint64, phase api.ActivityLocalPhase) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.finished || a.publish == nil || monitorID < a.activeMonitorID {
		return
	}
	if monitorID > a.activeMonitorID {
		a.activeMonitorID = monitorID
		a.activeStateSeq = 0
	}
	changed := a.event.LocalPhase != phase || a.event.Stalled
	a.event.LocalPhase = phase
	a.event.Stalled = false
	if changed {
		a.publish(a.event)
	}
}

// reportLocalPhase updates the local preparation phase and stalled flag on an
// open lease, rejecting delayed updates from superseded monitors or progress
// generations. Callers invoke this outside monitor locks; a.mu serializes
// lease publication so earlier generations cannot overtake newer ones.
func (a *activityLease) reportLocalPhase(monitorID, stateSeq uint64, phase api.ActivityLocalPhase, stalled bool) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.finished || a.publish == nil {
		return
	}
	if monitorID < a.activeMonitorID {
		return
	}
	if monitorID == a.activeMonitorID && stateSeq > 0 && stateSeq <= a.activeStateSeq {
		return
	}
	if monitorID > a.activeMonitorID {
		a.activeMonitorID = monitorID
		a.activeStateSeq = stateSeq
	} else if stateSeq > a.activeStateSeq {
		a.activeStateSeq = stateSeq
	}
	changed := a.event.LocalPhase != phase || a.event.Stalled != stalled
	a.event.LocalPhase = phase
	a.event.Stalled = stalled
	if changed {
		a.publish(a.event)
	}
}

// report publishes progress for an open lease. After the call returns, only
// command program edges publish: a detached program keeps changing until it
// settles, and the finished lease carries those changes as done events.
func (a *activityLease) report(progress api.ToolProgress) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.publish == nil {
		return
	}
	commandChanged := commandActivityEdge(a.event.Progress, &progress)
	if a.finished {
		if commandChanged {
			a.event.Progress = &progress
			a.publish(a.event)
		}
		return
	}
	phaseChanged := a.event.Progress == nil || a.event.Progress.Phase != progress.Phase
	a.event.Progress = &progress
	if phaseChanged || commandChanged || time.Since(a.lastProgress) >= time.Second {
		a.lastProgress = time.Now()
		a.publish(a.event)
	}
}

func (a *activityLease) finish() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.finished || a.publish == nil {
		return
	}
	a.finished = true
	a.event.Status = api.ActivityStatusDone
	a.publish(a.event)
}

func coordinatorLLMLoopProgress(profileID, surfaceID, activityLabel string, hostTurn bool, iterIndex, maxIter int, proseFinish bool) *api.CoordinatorLoopProgress {
	if !guard.IsCoordinatorProfile(profileID) {
		return nil
	}
	loop := &api.CoordinatorLoopProgress{
		Surface:           surfaceID,
		ActivityLabel:     strings.TrimSpace(activityLabel),
		Guarded:           true,
		ProvisionalHidden: surface.SurfaceDeliversReport(surfaceID),
		Iteration:         iterIndex + 1,
		MaxIterations:     maxIter,
		ProseFinish:       proseFinish,
	}
	if hostTurn {
		loop.HostTurn = true
	}
	return loop
}

func (l *promptContext) coordinatorSurfaceActivityLabel(surfaceID string) string {
	if l == nil || l.Deps.CoordinatorSurfaceActivityLabel == nil {
		return ""
	}
	return l.Deps.CoordinatorSurfaceActivityLabel(surfaceID)
}
