package progress

// PrerequisiteMissing reports whether gated work lacks a required session plan.
func PrerequisiteMissing(missing, workerChild, reviewLoopActive bool) bool {
	return !workerChild && !reviewLoopActive && missing
}

// PrerequisiteState captures session, workflow, and progress facts for gate checks.
type PrerequisiteState struct {
	SessionID        string
	RootSessionID    string
	Missing          bool
	OpenSteps        int
	WorkerChild      bool
	ReviewLoopActive bool
	Reconciliation   *Reconciliation
	// Unread is why some of these facts could not be read. They are then not known,
	// and only work that depends on them has to stop for it.
	Unread error
}
