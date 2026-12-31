package turnadmission

import (
	"context"
	"log/slog"
	"sync"

	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/session/submissions"
)

// roundEndDrains coalesces round-end dispatch of queued prompts per session.
// A pass may start while wait is blocked, so passes are counted under mu
// rather than with a WaitGroup, whose Add from zero must precede Wait.
type roundEndDrains struct {
	mu        sync.Mutex
	bySession map[string]*roundEndDrain
	running   int
	admitted  uint64
	idle      []chan struct{}
}

type roundEndDrain struct {
	cancel context.CancelFunc
	rerun  bool
}

// start registers a pass, or asks the running pass to rerun once.
func (d *roundEndDrains) start(parent context.Context, sessionID string) (context.Context, *roundEndDrain) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.admitted++
	if work := d.bySession[sessionID]; work != nil {
		work.rerun = true
		return nil, nil
	}
	if d.bySession == nil {
		d.bySession = make(map[string]*roundEndDrain)
	}
	ctx, cancel := context.WithCancel(parent)
	work := &roundEndDrain{cancel: cancel}
	d.bySession[sessionID] = work
	d.running++
	return ctx, work
}

// next consumes a rerun request, or retires the pass so a later start runs.
func (d *roundEndDrains) next(sessionID string, work *roundEndDrain) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.bySession[sessionID] != work {
		return false
	}
	if work.rerun {
		work.rerun = false
		return true
	}
	delete(d.bySession, sessionID)
	return false
}

// finish retires a pass that exited without consulting next.
func (d *roundEndDrains) finish(sessionID string, work *roundEndDrain) {
	d.mu.Lock()
	if d.bySession[sessionID] == work {
		delete(d.bySession, sessionID)
	}
	d.running--
	if d.running == 0 {
		for _, ch := range d.idle {
			close(ch)
		}
		d.idle = nil
	}
	d.mu.Unlock()
	work.cancel()
}

func (d *roundEndDrains) cancelAll() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, work := range d.bySession {
		work.cancel()
	}
}

// wait blocks until no pass is running; once ctx ends it cancels the passes
// and still waits for them to exit.
func (d *roundEndDrains) wait(ctx context.Context) {
	d.mu.Lock()
	if d.running == 0 {
		d.mu.Unlock()
		return
	}
	done := make(chan struct{})
	d.idle = append(d.idle, done)
	d.mu.Unlock()
	select {
	case <-done:
		return
	case <-ctx.Done():
	}
	d.cancelAll()
	<-done
}

func (d *roundEndDrains) epoch() uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.admitted
}

func (d *roundEndDrains) busy() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.running > 0
}

// RoundEnd reports the end of the chat's round and dispatches receipts that the
// turn-end check left queued because the round was still open. The report comes
// after their dispatch, so that a waiting save does not start before them.
func (m *Service) RoundEnd(ctx context.Context, sessionID string) {
	if m == nil || (m.sessionStore == nil || m.submissionStore == nil) {
		return
	}
	// The dispatch asks again under the gate, so an unread answer does not lose the queue.
	if stopping, err := m.Gate.InProgress(ctx, sessionID); err == nil && stopping {
		return
	}
	queued, err := m.submissionStore.ListQueuedUserPromptSubmissions(ctx, sessionID)
	if err != nil {
		slog.ErrorContext(ctx, "read queued prompts at round end", "session_id", sessionID, "error", err)
	}
	if !m.RoundComplete(ctx, sessionID) {
		return
	}
	// A partial list cannot start a drain. The save checks for pending
	// submissions independently before it can run.
	if err != nil || len(queued) == 0 {
		m.MaybePromote(ctx, sessionID)
		return
	}
	// The notifying goroutine may hold the dispatch lane, or carry a lane
	// marker copied from another goroutine; this pass takes its own lane.
	parent := context.WithoutCancel(ctx)
	parent = submissions.Detached(parent)
	drainCtx, work := m.roundEndDrains.start(parent, sessionID)
	if work == nil {
		return
	}
	go func() {
		defer m.roundEndDrains.finish(sessionID, work)
		defer observability.GuardPanic("session.round_end_drain")
		for {
			if err := m.Submissions.DrainPromptSubmissions(drainCtx, sessionID); err != nil {
				LogTurnFailure(drainCtx, sessionID, err)
			}
			if !m.roundEndDrains.next(sessionID, work) {
				m.MaybePromote(drainCtx, sessionID)
				return
			}
		}
	}()
}
