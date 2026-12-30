package watch

// SessionOwner returns the session-level watch owner for sessionID.
func SessionOwner(sessionID string) Owner {
	return Owner{Kind: OwnerSession, SessionID: sessionID}.Normalized()
}

// JobOwner returns the worker-job watch owner for sessionID and workerJobID.
func JobOwner(sessionID, workerJobID string) Owner {
	return Owner{Kind: OwnerJob, SessionID: sessionID, WorkerJobID: workerJobID}.Normalized()
}
