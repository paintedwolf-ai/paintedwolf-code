package command

// LimitSessionSpill gives one session a smaller output account than the catalog declares.
func LimitSessionSpill(r *ProgramRuntime, sessionID string, maximum int64) {
	account := r.sessionResources(sessionID)
	account.mu.Lock()
	defer account.mu.Unlock()
	account.limit = maximum
}
