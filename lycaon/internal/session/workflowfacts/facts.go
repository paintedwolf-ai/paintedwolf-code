package workflowfacts

// UnreadError reports a fact of the session's workflow that could not be read.
// What the fact decides is held, neither allowed nor failed.
type UnreadError struct {
	Fact  string
	Cause error
}

func (e *UnreadError) Error() string { return "read " + e.Fact + ": " + e.Cause.Error() }
func (e *UnreadError) Unwrap() error { return e.Cause }

type ActiveWorkflowManifest struct {
	CoordinatorProfile string
	Rules              []string
	HostPhaseAdvance   bool
	Archive            string
}

// ReportPhase is where a run stands against the phase that delivers its report.
// The zero value is a run whose workflow declares none.
type ReportPhase struct {
	Phase    string
	Declared bool
	// Ahead reports that the run has not reached the declared report phase.
	Ahead bool
}

// PendingObligations names the phase's obligations that have not settled.
type PendingObligations struct {
	Phase string
	Kinds []string
}

// ParallelTaskLimits are the worker limits a phase declares; zero leaves a
// limit to the host.
type ParallelTaskLimits struct {
	Total int
	Read  int
	Write int
}
type WorkflowCloseoutGateState struct {
	Gated      bool
	Phase      string
	OpenLeaves []string
}
type ResolvedWorkflowRequest struct {
	RunID            string
	OpeningMessageID string
	Text             string
}
