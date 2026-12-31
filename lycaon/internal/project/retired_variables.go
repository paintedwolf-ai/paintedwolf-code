package project

import (
	"sync"

	"github.com/lycaon/lycaon/internal/projectroot"
)

// retiredVariables remembers the folder variable names a project gave up in
// this engine run, so that none of them names another folder later.
type retiredVariables struct {
	mu        sync.Mutex
	history   *projectroot.History
	byProject map[string]map[string]struct{}
}

func (v *retiredVariables) bind(history *projectroot.History) {
	v.mu.Lock()
	v.history = history
	v.mu.Unlock()
}

func (v *retiredVariables) names(projectID string) map[string]struct{} {
	v.mu.Lock()
	defer v.mu.Unlock()
	var out map[string]struct{}
	if v.history != nil {
		out = v.history.RetiredVariables(projectID)
	}
	if local := v.byProject[projectID]; len(local) > 0 {
		if out == nil {
			out = make(map[string]struct{}, len(local))
		}
		for name := range local {
			out[name] = struct{}{}
		}
	}
	return out
}

// record retires name after a root detach, rename, or promotion transaction
// has committed. Caller must hold the project's folder lock.
func (v *retiredVariables) record(projectID, name string) {
	if projectID == "" || name == "" {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.byProject == nil {
		v.byProject = map[string]map[string]struct{}{}
	}
	set := v.byProject[projectID]
	if set == nil {
		set = map[string]struct{}{}
		v.byProject[projectID] = set
	}
	set[name] = struct{}{}
}
