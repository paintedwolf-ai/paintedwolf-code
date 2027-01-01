package promptsource

import (
	"context"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/session/batchcontrol"
	"github.com/lycaon/lycaon/internal/session/processcontrol"
	"github.com/lycaon/lycaon/pkg/api"
)

type Control struct {
	Batch        *batchcontrol.Service
	Stops        WorkerStops
	Instructions WorkerInstructions
	Approvals    WorkflowApprovals
	Obligations  WorkflowObligations
	Processes    *processcontrol.Service
	Runtime      *coordinator.Runtime
	Workflow     WorkflowRunnable
	WorkerCycles WorkflowWorkerCycles
}

// WorkerStops reads the coordinator's stop that a worker child has yet to close
// out for.
type WorkerStops interface {
	RequestedStop(ctx context.Context, childSessionID string) (reason string, requested bool, err error)
}

// WorkerInstructions reads the instructions a running round has yet to read.
type WorkerInstructions interface {
	InstructionWaiting(ctx context.Context, jobID string) (bool, error)
}

// workerStopPending reports whether a worker child should end its tool loop.
// A failed read is returned as an error rather than treated as no stop.
func (m *Control) workerStopPending(ctx context.Context, sess *api.Session) (string, bool, error) {
	if m.Stops == nil || sess == nil || !sess.IsWorkerChild() {
		return "", false, nil
	}
	return m.Stops.RequestedStop(ctx, sess.ID)
}

func (m *Control) Build() promptloop.ControlDeps {
	deps := promptloop.ControlDeps{
		ReconcileCoordinatorBatch: func(ctx context.Context, sessionID string) {
			m.Batch.Reconcile(ctx, sessionID)
		},
	}
	deps.AssertRunnable = m.AssertRunnable
	deps.WorkerGracefulCancelPending = m.workerStopPending
	if m.Instructions != nil {
		deps.WorkerInstructionWaiting = m.Instructions.InstructionWaiting
	}
	deps.HumanApprovalAwaiting = func(ctx context.Context, sessionID string) (bool, error) {
		if m == nil || m.Approvals == nil {
			return false, nil
		}
		return m.Approvals.HumanApprovalAwaiting(ctx, sessionID)
	}
	deps.HostObligationHeld = func(ctx context.Context, sessionID string) (bool, error) {
		if m == nil || m.Obligations == nil {
			return false, nil
		}
		return m.Obligations.HostObligationHeld(ctx, sessionID)
	}
	deps.ParkBlockedLiveCommands = m.ParkBlockedLiveCommands

	return deps
}

func (m *Control) AssertRunnable(ctx context.Context, sessionID string) error {
	if m == nil || m.Workflow == nil {
		return nil
	}
	if err := m.Workflow.AssertSessionRunnable(ctx, sessionID); err != nil {
		return err
	}
	if m.WorkerCycles != nil {
		return m.WorkerCycles.ReconcileWorkerCycle(ctx, sessionID)
	}
	return nil
}

func (m *Control) ParkBlockedLiveCommands(ctx context.Context, sessionID string) bool {
	if m == nil || m.Processes.Background == nil || strings.TrimSpace(sessionID) == "" {
		return false
	}
	jobs := m.Processes.Background.ActiveJobs(sessionID)
	if len(jobs) == 0 {
		return false
	}
	handles := make([]string, 0, len(jobs))
	for _, job := range jobs {
		if handle := strings.TrimSpace(job.Handle); handle != "" {
			handles = append(handles, handle)
		}
	}
	if len(handles) == 0 {
		return false
	}
	loop := m.Runtime.CoordinatorLoop()
	loop.Waits.EnterSleep(
		ctx,
		sessionID,
		time.Now().UTC().Add(time.Duration(loopwake.DefaultWaitSeconds)*time.Second),
		"waiting for active command after blocked turn",
		[]loopwake.WaitTrigger{loopwake.WaitTriggerTimer, loopwake.WaitTriggerProcessDone},
		handles,
		loopwake.SleepMoverHost,
		loopwake.SleepHoldParkedProgram,
	)
	loop.Waits.MarkWaitCalled(sessionID)
	// Completion between the job snapshot and EnterSleep needs an explicit wake.
	if !m.Processes.Background.HasRunningHandles(sessionID, handles) {
		loop.Nudges.NudgeProcessFinished(ctx, sessionID, handles[0], anchor.Envelope{})
	}
	return true
}
