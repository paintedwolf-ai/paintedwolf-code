package loopwake

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/api"
)

type WorkerCyclesDeps struct {
	GetSession          func(ctx context.Context, sessionID string) (*api.Session, error)
	ParentWorkerReading ParentWorkerReading
	JobOwed             func(ctx context.Context, sessionID, jobID string) (bool, error)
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

// ReadParent returns the parent-scoped worker reading and whether its durable
// generation is authoritative for transactional checks.
func (l *WorkerCycles) ReadParent(ctx context.Context, sessionID string) (workeroutcomes.ParentReading, bool, error) {
	deps := l.loopDeps()
	if deps.ParentWorkerReading == nil || deps.GetSession == nil {
		unk := &workeroutcomes.ReadUnknownError{
			Kind:      workeroutcomes.ReadUnknownMissingDependencies,
			SessionID: sessionID,
			Detail:    "worker reading or session lookup not configured",
		}
		return workeroutcomes.ParentReading{Known: false, Unknown: unk}, false, unk
	}
	sess, err := deps.GetSession(ctx, sessionID)
	if errors.Is(err, store.ErrSessionNotFound) {
		return workeroutcomes.ParentReading{Known: true}, false, nil
	}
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

// WakeAdmissible reports whether the session's workers leave it something to do:
// all are done, or one needs an answer.
func (l *WorkerCycles) WakeAdmissible(ctx context.Context, sessionID string) (bool, error) {
	return l.wakeAdmissionState(ctx, sessionID, "")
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

// endSettledWorkerWait ends the session's wait on a settled job that no owed
// row covers, such as one its coordinator stopped. A row decides for its own
// job, but it may be closed or acted on before the host settles the job, so a
// wait whose whole set has finished ends here as well.
func (l *WorkerCycles) endSettledWorkerWait(ctx context.Context, sessionID string, settled pendingLoopWake) {
	if strings.TrimSpace(settled.completingJobID) == "" {
		return
	}
	owed := false
	if read := l.loopDeps().JobOwed; read != nil {
		var err error
		if owed, err = read(ctx, sessionID, settled.completingJobID); err != nil {
			l.Nudges.holdUnread(ctx, sessionID, settled, err)
			return
		}
	}
	l.Subscriptions.resolveSubscribedWait(ctx, sessionID, settled, owed)
}

func (l *WorkerCycles) OnWorkerCycleTerminal(ctx context.Context, sessionID, completingJobID string) {
	l.Nudges.dropDeferredRunningWorkerWakes(sessionID, completingJobID)
	l.endSettledWorkerWait(ctx, sessionID, pendingLoopWake{
		wake: anchor.WorkerTaskFinished, legID: completingJobID, completingJobID: completingJobID, endsWaitOnly: true,
	})
	l.Nudges.flushDeferredWhenWorkerCycleIdle(ctx, sessionID, completingJobID)
	if !l.workerCycleIdle(ctx, sessionID, completingJobID) {
		return
	}
	l.Waits.maybeDisarmTimerOnBatchTerminal(ctx, sessionID)
	// Outcome acknowledgement releases the worker slot before the coordinator turn.
	l.Nudges.schedulePendingDrain(ctx, sessionID, false)
}
