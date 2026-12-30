package projectremoval

import (
	"context"

	wire "github.com/lycaon/lycaon/pkg/api"
)

func (o *Owner) live(projectID, operationID string) (wire.ProjectRemovalResult, bool) {
	o.activeMu.RLock()
	defer o.activeMu.RUnlock()
	result, ok := o.active[operationID]
	return result, ok && result.ProjectID == projectID
}

func (o *Owner) liveCancel(projectID, operationID string) (wire.ProjectRemovalResult, context.CancelFunc, bool) {
	o.activeMu.Lock()
	defer o.activeMu.Unlock()
	result, ok := o.active[operationID]
	if !ok || result.ProjectID != projectID {
		return wire.ProjectRemovalResult{}, nil, false
	}
	if o.canceled == nil {
		o.canceled = make(map[string]bool)
	}
	o.canceled[operationID] = true
	return result, o.cancels[operationID], true
}

func (o *Owner) setCancel(operationID string, cancel context.CancelFunc) {
	o.activeMu.Lock()
	defer o.activeMu.Unlock()
	if o.cancels == nil {
		o.cancels = make(map[string]context.CancelFunc)
	}
	o.cancels[operationID] = cancel
	if o.canceled[operationID] && cancel != nil {
		cancel()
	}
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
}
