package projectremoval

import wire "github.com/lycaon/lycaon/pkg/api"

func (o *Owner) live(projectID, operationID string) (wire.ProjectRemovalResult, bool) {
	o.activeMu.RLock()
	defer o.activeMu.RUnlock()
	running, ok := o.active[operationID]
	if !ok || running.result.ProjectID != projectID {
		return wire.ProjectRemovalResult{}, false
	}
	return running.result, true
}

// liveForProject returns the accepted operation that still runs in the project.
func (o *Owner) liveForProject(projectID string) (wire.ProjectRemovalResult, bool) {
	o.activeMu.RLock()
	defer o.activeMu.RUnlock()
	for _, running := range o.active {
		if running.result.ProjectID == projectID {
			return running.result, true
		}
	}
	return wire.ProjectRemovalResult{}, false
}

func (o *Owner) track(result wire.ProjectRemovalResult) {
	o.activeMu.Lock()
	defer o.activeMu.Unlock()
	if o.active == nil {
		o.active = make(map[string]*activeRemoval)
	}
	result.Progress = &wire.ProjectRemovalProgress{Phase: phasePreparing}
	o.active[result.OperationID] = &activeRemoval{result: result}
}

func (o *Owner) progress(operationID string, progress wire.ProjectRemovalProgress) {
	o.activeMu.Lock()
	defer o.activeMu.Unlock()
	if running, ok := o.active[operationID]; ok {
		running.result.Progress = &progress
	}
}

func (o *Owner) forget(operationID string) {
	o.activeMu.Lock()
	defer o.activeMu.Unlock()
	delete(o.active, operationID)
}
