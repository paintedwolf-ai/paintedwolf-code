package loopwake

import (
	"context"
	"fmt"
	"log/slog"
	"sync"

	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/api"
)

type WorkerCyclesDeps struct {
	GetSession          func(ctx context.Context, sessionID string) (*api.Session, error)
	ParentWorkerReading ParentWorkerReading
	WorkerCycleIdle     WorkerCycleIdle
}
type WorkerCycles struct {
	depsMu        sync.RWMutex
	deps          WorkerCyclesDeps
	Nudges        *Nudges
	Subscriptions *WaitSubscriptions
	Waits         *Waits
}

func (l *WorkerCycles) setDeps(deps WorkerCyclesDeps) {
	l.depsMu.Lock()
	l.deps = deps
	l.depsMu.Unlock()
}
func (l *WorkerCycles) loopDeps() WorkerCyclesDeps {
	if l == nil {
		return WorkerCyclesDeps{}
	}
	l.depsMu.RLock()
	defer l.depsMu.RUnlock()
	return l.deps
}
func (l *WorkerCycles) hasWorkerStateSource() bool {
	if l == nil {
		return false
	}
	deps := l.loopDeps()
	return deps.ParentWorkerReading != nil || deps.WorkerCycleIdle != nil
}
func (l *WorkerCycles) hasParentWorkerReading() bool {
	if l == nil {
		return false
	}
	return l.loopDeps().ParentWorkerReading != nil
}

// ReadParent returns the parent-scoped worker reading and whether its durable
// generation is authoritative for transactional checks.
func (l *WorkerCycles) ReadParent(ctx context.Context, sessionID string) (workeroutcomes.ParentReading, bool, error) {
	if l == nil {
		return workeroutcomes.ParentReading{Known: true}, false, nil
	}
	deps := l.loopDeps()
	if deps.ParentWorkerReading == nil {
		return workeroutcomes.ParentReading{}, false, nil
	}
	if deps.GetSession == nil {
		unk := &workeroutcomes.ReadUnknownError{
			Kind:      workeroutcomes.ReadUnknownMissingDependencies,
			SessionID: sessionID,
			Detail:    "session lookup not configured",
		}
		return workeroutcomes.ParentReading{Known: false, Unknown: unk}, false, unk
	}
	sess, err := deps.GetSession(ctx, sessionID)
	if err != nil {
		unk := unknownReadError(err, nil, sessionID, "session lookup failed")
		return workeroutcomes.ParentReading{Known: false, Unknown: unk}, false, unk
	}
	if sess == nil {
		return workeroutcomes.ParentReading{Known: true}, false, nil
	}
	reading, err := deps.ParentWorkerReading(ctx, sess)
	if err != nil || !reading.Known {
		unk := unknownReadError(err, reading.Unknown, sessionID, "parent worker reading failed")
		reading.Known = false
		reading.Unknown = unk
		return reading, false, unk
	}
	return reading, true, nil
}

// WholeSetWait evaluates whole-set wait readiness from the shared parent
// reading. Returns the projection, whether Generation is backed by durable
// parent generation tracking, and any typed read error. An error or unknown
// reading never returns Satisfied=true.
func (l *WorkerCycles) WholeSetWait(ctx context.Context, sessionID, completingJobID string) (workeroutcomes.WholeSetProjection, bool, error) {
	if l == nil {
		return workeroutcomes.WholeSetProjection{Known: true, Satisfied: true}, false, nil
	}
	deps := l.loopDeps()
	if deps.ParentWorkerReading != nil {
		reading, hasGen, err := l.ReadParent(ctx, sessionID)
		if err != nil || !reading.Known {
			unk := unknownReadError(err, reading.Unknown, sessionID, "parent worker reading failed")
			return workeroutcomes.WholeSetProjection{
				Known:           false,
				Unknown:         unk,
				Generation:      reading.Generation,
				Satisfied:       false,
				InterruptReason: workeroutcomes.WaitInterruptUnknown,
			}, false, unk
		}
		return reading.WholeSetWait(completingJobID), hasGen, nil
	}
	if deps.WorkerCycleIdle == nil {
		return workeroutcomes.WholeSetProjection{Known: true, Satisfied: true}, false, nil
	}
	if deps.GetSession == nil {
		unk := &workeroutcomes.ReadUnknownError{
			Kind:      workeroutcomes.ReadUnknownMissingDependencies,
			SessionID: sessionID,
			Detail:    "session lookup not configured",
		}
		return workeroutcomes.WholeSetProjection{
			Known:           false,
			Unknown:         unk,
			Satisfied:       false,
			InterruptReason: workeroutcomes.WaitInterruptUnknown,
		}, false, unk
	}
	sess, err := deps.GetSession(ctx, sessionID)
	if err != nil {
		unk := unknownReadError(err, nil, sessionID, "session lookup failed")
		return workeroutcomes.WholeSetProjection{
			Known:           false,
			Unknown:         unk,
			Satisfied:       false,
			InterruptReason: workeroutcomes.WaitInterruptUnknown,
		}, false, unk
	}
	if sess == nil {
		return workeroutcomes.WholeSetProjection{Known: true, Satisfied: true}, false, nil
	}
	idle, err := deps.WorkerCycleIdle(ctx, sess, completingJobID)
	if err != nil {
		unk := unknownReadError(err, nil, sessionID, "worker cycle read failed")
		return workeroutcomes.WholeSetProjection{
			Known:           false,
			Unknown:         unk,
			Satisfied:       false,
			InterruptReason: workeroutcomes.WaitInterruptUnknown,
		}, false, unk
	}
	return workeroutcomes.WholeSetProjection{Known: true, Satisfied: idle}, false, nil
}

func unknownReadError(err error, existing *workeroutcomes.ReadUnknownError, sessionID, detail string) *workeroutcomes.ReadUnknownError {
	if existing != nil {
		return existing
	}
	if unk, ok := workeroutcomes.IsReadUnknown(err); ok {
		return unk
	}
	return &workeroutcomes.ReadUnknownError{
		Kind:      workeroutcomes.ReadUnknownReadFailed,
		SessionID: sessionID,
		Detail:    detail,
		Err:       err,
	}
}

func (l *WorkerCycles) WorkerCycleIsIdle(ctx context.Context, sessionID string) bool {
	return l.workerCycleIdle(ctx, sessionID, "")
}

// workerWakeProjectionAdmissible reports whether a whole-set projection admits
// ordinary coordinator wakes (either the cycle is satisfied or an actionable
// decision or prerequisite interrupt is open). Strict idle checks (quiescence
// and timer disarm) continue to use workerCycleIdle (proj.Satisfied only).
func workerWakeProjectionAdmissible(proj workeroutcomes.WholeSetProjection) bool {
	return proj.Satisfied ||
		proj.InterruptReason == workeroutcomes.WaitInterruptDecision ||
		proj.InterruptReason == workeroutcomes.WaitInterruptPrerequisiteAction
}

func (l *WorkerCycles) wakeAdmissionState(ctx context.Context, sessionID, completingJobID string) (admissible bool, readErr error) {
	proj, _, err := l.WholeSetWait(ctx, sessionID, completingJobID)
	if err != nil {
		return false, err
	}
	if !proj.Known {
		if proj.Unknown != nil {
			return false, proj.Unknown
		}
		return false, fmt.Errorf("worker cycle state unknown")
	}
	return workerWakeProjectionAdmissible(proj), nil
}

func (l *WorkerCycles) workerCycleIdle(ctx context.Context, sessionID, completingJobID string) bool {
	proj, _, err := l.WholeSetWait(ctx, sessionID, completingJobID)
	if err != nil || !proj.Known {
		slog.WarnContext(ctx, "worker cycle read failed; treating cycle as unknown (not idle)",
			"component", "coordinator_loop", "session_id", sessionID, "error", err)
		return false
	}
	return proj.Satisfied
}
func (l *WorkerCycles) OnWorkerCycleTerminal(ctx context.Context, sessionID, completingJobID string) {
	l.Nudges.dropDeferredRunningWorkerWakes(sessionID, completingJobID)
	l.Subscriptions.resolveSubscribedWorkerWait(ctx, sessionID, completingJobID)
	l.Nudges.flushDeferredWhenWorkerCycleIdle(ctx, sessionID, completingJobID)
	if !l.workerCycleIdle(ctx, sessionID, completingJobID) {
		return
	}
	l.Waits.maybeDisarmTimerOnBatchTerminal(ctx, sessionID)
	// Outcome acknowledgement releases the worker slot before the coordinator turn.
	l.Nudges.schedulePendingDrain(ctx, sessionID, false)
}
