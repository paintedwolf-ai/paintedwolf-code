package loopguard

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
)

// SetProgressPrerequisiteResolver connects current prerequisites from the root session.
func (g *MemoryDoomLoopGuard) SetProgressPrerequisiteResolver(resolve func(context.Context, string) (progress.PrerequisiteState, error)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.progressState = resolve
}

func (g *MemoryDoomLoopGuard) resolvedProgressPrerequisite(ctx context.Context, sessionID, key string) (string, error) {
	g.mu.RLock()
	resolve := g.progressState
	states, _ := g.states.Load(sessionID)
	code := ""
	if state := states[key]; state != nil {
		code = state.lastCode
	}
	g.mu.RUnlock()
	if resolve == nil || code != policycode.ProgressMissing.String() && code != policycode.ProgressReconciliationRequired.String() {
		return "", nil
	}
	state, err := resolve(ctx, sessionID)
	if err != nil {
		return "", err
	}
	if state.SessionID != sessionID || state.RootSessionID == "" {
		return "", fmt.Errorf("progress prerequisite state does not match session")
	}
	if state.Unread != nil {
		return "", state.Unread
	}
	resolved := false
	switch code {
	case policycode.ProgressMissing.String():
		resolved = !progress.PrerequisiteMissing(state.Missing, state.WorkerChild, state.ReviewLoopActive)
	case policycode.ProgressReconciliationRequired.String():
		resolved = state.WorkerChild || state.Reconciliation == nil
	}
	if resolved {
		return code, nil
	}
	return "", nil
}
