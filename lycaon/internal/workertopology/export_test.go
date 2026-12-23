package workertopology

// SetOnAbortWaitingForTest registers a deterministic synchronization hook called
// when AbortBatch has marked a batch aborting and is about to wait for in-flight
// dispatches to drain.
func SetOnAbortWaitingForTest(r *Runtime, fn func(batchID string)) {
	r.mu.Lock()
	r.onAbortWaiting = fn
	r.mu.Unlock()
}

// SetOnAfterAdmitForTest registers a deterministic synchronization hook called
// immediately after AdmitRound succeeds and before the post-admit abort check.
func SetOnAfterAdmitForTest(r *Runtime, fn func(batchID, unitID, jobID string)) {
	r.mu.Lock()
	r.onAfterAdmit = fn
	r.mu.Unlock()
}
