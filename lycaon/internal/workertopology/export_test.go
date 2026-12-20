package workertopology

// SetOnAbortWaitingForTest registers a deterministic synchronization hook called
// when AbortBatch has marked a batch aborting and is about to wait for in-flight
// dispatches to drain.
func SetOnAbortWaitingForTest(r *Runtime, fn func(batchID string)) {
	r.mu.Lock()
	r.onAbortWaiting = fn
	r.mu.Unlock()
}
