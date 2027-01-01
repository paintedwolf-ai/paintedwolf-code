package projectremoval

import (
	"context"
	"errors"
	"fmt"
	"sync"

	wire "github.com/lycaon/lycaon/pkg/api"
)

// CancelGate lets either a person's cancel or the point of no return win, never
// both. Without one, a removal cannot be canceled.
type CancelGate struct {
	folder bool
	// commit records the point of no return and returns the context that a cancel
	// no longer reaches.
	commit            func() (context.Context, error)
	mu                sync.Mutex
	workStopped       bool
	overlaysDiscarded int
	pointPassed       bool
}

// RecordWorkStopped notes that work was asked to stop.
func (g *CancelGate) RecordWorkStopped() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.workStopped = true
	g.mu.Unlock()
}

// RecordOverlayDiscarded notes that one unmerged worker result was discarded.
func (g *CancelGate) RecordOverlayDiscarded() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.overlaysDiscarded++
	g.mu.Unlock()
}

// WorkMayHaveBeenStopped reports whether any stop call has already begun.
func (g *CancelGate) WorkMayHaveBeenStopped() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.workStopped
}

func (g *CancelGate) passed() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.pointPassed
}

// EnterPointOfNoReturn records that the removal can no longer be undone, unless
// a cancel came first. Continue with the returned context, which only the
// shutdown of the host ends.
func (g *CancelGate) EnterPointOfNoReturn(ctx context.Context) (context.Context, error) {
	if g == nil {
		return ctx, nil
	}
	committed, err := g.commit()
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	g.pointPassed = true
	g.mu.Unlock()
	return committed, nil
}

// refusal names the cancel as the reason when it ended the attempt.
func (g *CancelGate) refusal(ctx context.Context, err error) error {
	if err == nil || g.passed() || (!errors.Is(err, ErrUserCanceled) && !errors.Is(context.Cause(ctx), ErrUserCanceled)) {
		return err
	}
	return &Failure{Code: wire.ApiErrorCodeProjectRemovalCanceled, Message: g.canceledMessage()}
}

func (g *CancelGate) canceledMessage() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	message := "Project deletion was canceled."
	if g.folder {
		message = "Folder removal was canceled."
	}
	discarded := fmt.Sprintf("%d unmerged worker results were discarded.", g.overlaysDiscarded)
	if g.overlaysDiscarded == 1 {
		discarded = "1 unmerged worker result was discarded."
	}
	switch {
	case g.workStopped && g.overlaysDiscarded > 0:
		return message + " In-flight work may already have been stopped, and " + discarded
	case g.workStopped:
		return message + " In-flight work may already have been stopped."
	case g.overlaysDiscarded > 0:
		return message + " " + discarded
	}
	return message + " No work was stopped and no unmerged results were discarded."
}

// Cancel stops a running removal before its point of no return. After it, the
// answer is ErrCancelTooLate, and ErrAlreadyFinished once the removal has ended.
func (o *Owner) Cancel(ctx context.Context, projectID, operationID string) (wire.ProjectRemovalResult, error) {
	result, status := o.cancelLive(projectID, operationID)
	switch status {
	case cancelStatusActive:
		return result, nil
	case cancelStatusCommitted:
		return wire.ProjectRemovalResult{}, ErrCancelTooLate
	case cancelStatusNotLive:
	}
	row, found, err := o.Store.read(ctx, operationID)
	if err != nil {
		return wire.ProjectRemovalResult{}, err
	}
	if !found || row.ProjectID != projectID {
		return wire.ProjectRemovalResult{}, ErrOperationNotFound
	}
	return wire.ProjectRemovalResult{}, ErrAlreadyFinished
}

type cancelStatus int

const (
	cancelStatusNotLive cancelStatus = iota
	cancelStatusActive
	cancelStatusCommitted
)

// activeRemoval is an accepted operation until its run has ended.
type activeRemoval struct {
	result wire.ProjectRemovalResult
	// cancel is nil until the run begins; canceled keeps a cancel that came before.
	cancel              context.CancelCauseFunc
	canceled, committed bool
}

func (o *Owner) cancelLive(projectID, operationID string) (wire.ProjectRemovalResult, cancelStatus) {
	o.activeMu.Lock()
	defer o.activeMu.Unlock()
	running, ok := o.active[operationID]
	if !ok || running.result.ProjectID != projectID {
		return wire.ProjectRemovalResult{}, cancelStatusNotLive
	}
	if running.committed {
		return wire.ProjectRemovalResult{}, cancelStatusCommitted
	}
	running.canceled = true
	if running.cancel != nil {
		running.cancel(ErrUserCanceled)
	}
	return running.result, cancelStatusActive
}

func (o *Owner) setCancel(operationID string, cancel context.CancelCauseFunc) {
	o.activeMu.Lock()
	defer o.activeMu.Unlock()
	running, ok := o.active[operationID]
	if !ok {
		return
	}
	running.cancel = cancel
	if running.canceled {
		cancel(ErrUserCanceled)
	}
}

// commitLive closes the operation to a cancel, unless one came first.
func (o *Owner) commitLive(operationID string) error {
	o.activeMu.Lock()
	defer o.activeMu.Unlock()
	running, ok := o.active[operationID]
	if !ok {
		return nil
	}
	if running.canceled {
		return ErrUserCanceled
	}
	running.committed = true
	return nil
}
