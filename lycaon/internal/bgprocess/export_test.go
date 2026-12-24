package bgprocess

import "strings"

// ListenerSweepRunning reports whether the periodic listener sweep loop is live.
func (r *ProcessLifecycle) ListenerSweepRunning() bool {
	r.sweeper.loopMu.Lock()
	defer r.sweeper.loopMu.Unlock()
	return r.sweeper.loopDone != nil
}

// LiveOutputBudgetBytes returns the currently charged live-output bytes (on-disk
// leaves plus pending replacement reservations) for sessionID.
func (r *Registry) LiveOutputBudgetBytes(sessionID string) int64 {
	if r == nil || r.Output == nil {
		return 0
	}
	sessionID = strings.TrimSpace(sessionID)
	r.Output.liveBudgetMu.Lock()
	defer r.Output.liveBudgetMu.Unlock()
	var total int64
	for _, hb := range r.Output.liveBudget[sessionID] {
		total += hb.total()
	}
	return total
}
