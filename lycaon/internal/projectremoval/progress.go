package projectremoval

import (
	"context"
	"fmt"

	wire "github.com/lycaon/lycaon/pkg/api"
)

func (o *Owner) live(projectID, operationID string) (wire.ProjectRemovalResult, bool) {
	o.activeMu.RLock()
	defer o.activeMu.RUnlock()
	result, ok := o.active[operationID]
	return result, ok && result.ProjectID == projectID
}

type cancelStatus int

const (
	cancelStatusNotLive cancelStatus = iota
	cancelStatusActive
	cancelStatusCommitted
)

func (o *Owner) liveCancel(projectID, operationID string) (wire.ProjectRemovalResult, context.CancelCauseFunc, cancelStatus) {
	o.activeMu.Lock()
	defer o.activeMu.Unlock()
	result, ok := o.active[operationID]
	if !ok || result.ProjectID != projectID {
		return wire.ProjectRemovalResult{}, nil, cancelStatusNotLive
	}
	if o.committed[operationID] {
		return wire.ProjectRemovalResult{}, nil, cancelStatusCommitted
	}
	if o.canceled == nil {
		o.canceled = make(map[string]bool)
	}
	o.canceled[operationID] = true
	return result, o.cancels[operationID], cancelStatusActive
}

func (o *Owner) setCancel(operationID string, cancel context.CancelCauseFunc) {
	o.activeMu.Lock()
	defer o.activeMu.Unlock()
	if o.cancels == nil {
		o.cancels = make(map[string]context.CancelCauseFunc)
	}
	o.cancels[operationID] = cancel
	if o.canceled[operationID] && cancel != nil {
		cancel(ErrUserCanceled)
	}
}

func (o *Owner) commitOperation(operationID string, commitCtx context.Context) (context.Context, error) {
	o.activeMu.Lock()
	if o.canceled[operationID] {
		o.activeMu.Unlock()
		return nil, ErrUserCanceled
	}
	if o.committed == nil {
		o.committed = make(map[string]bool)
	}
	o.committed[operationID] = true
	delete(o.cancels, operationID)
	persisted, hasActive := o.active[operationID]
	if hasActive {
		persisted.Progress = &wire.ProjectRemovalProgress{Phase: "chats"}
	}
	o.activeMu.Unlock()
	if o.Store != nil && hasActive {
		if err := o.Store.save(context.WithoutCancel(commitCtx), persisted, false); err != nil {
			return nil, fmt.Errorf("record deletion point of no return: %w", err)
		}
		// Shown only once stored, so a restart never contradicts what was shown.
		o.progress(operationID, *persisted.Progress)
	}
	return commitCtx, nil
}

// liveForProject reports whether any accepted operation for the project is still running.
func (o *Owner) liveForProject(projectID string) bool {
	o.activeMu.RLock()
	defer o.activeMu.RUnlock()
	for _, result := range o.active {
		if result.ProjectID == projectID {
			return true
		}
	}
	return false
}

func (o *Owner) track(result wire.ProjectRemovalResult) {
	o.activeMu.Lock()
	defer o.activeMu.Unlock()
	if o.active == nil {
		o.active = make(map[string]wire.ProjectRemovalResult)
	}
	result.Progress = &wire.ProjectRemovalProgress{Phase: "preparing"}
	o.active[result.OperationID] = result
}

func (o *Owner) progress(operationID string, progress wire.ProjectRemovalProgress) {
	o.activeMu.Lock()
	defer o.activeMu.Unlock()
	result, ok := o.active[operationID]
	if !ok {
		return
	}
	result.Progress = &progress
	o.active[operationID] = result
}

func (o *Owner) forget(operationID string) {
	o.activeMu.Lock()
	defer o.activeMu.Unlock()
	delete(o.active, operationID)
	delete(o.cancels, operationID)
	delete(o.canceled, operationID)
	delete(o.committed, operationID)
}
