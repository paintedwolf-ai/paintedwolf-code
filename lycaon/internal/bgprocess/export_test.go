package bgprocess

// ListenerSweepRunning reports whether the periodic listener sweep loop is live.
func (r *ProcessLifecycle) ListenerSweepRunning() bool {
	r.sweeper.loopMu.Lock()
	defer r.sweeper.loopMu.Unlock()
	return r.sweeper.loopDone != nil
}

// OnStop has fn run when the job is asked to stop, before it gets any signal.
func (r *Registry) OnStop(sessionID, handle string, fn func(TerminationReason)) {
	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	r.jobs.sessions[sessionID][handle].onStop = fn
}
