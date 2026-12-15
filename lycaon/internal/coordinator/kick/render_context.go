package kick

import (
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/pkg/api"
)

// WorkerObservation binds a staged result to its live job claim.
type WorkerObservation struct {
	Attempt  int
	Decision api.WorkerDecisionRequest
}

// CoordinatorKickRenderContext carries prompt-time host state.
type CoordinatorKickRenderContext struct {
	// Reader projects the model call carrying this kick.
	Reader       prompts.Reader
	WorkflowID   string
	CurrentPhase string
	BatchPhase   string
	BatchSeq     int
	// WorkersInFlight counts running and pending worker jobs at render time.
	WorkersInFlight int
	// PendingOverlays counts results awaiting landing; the roster names them.
	PendingOverlays int
	// CompletedResult holds the live result notice for the staged worker-finished kick's subject job.
	CompletedResult map[string]any
	ObservedWorker  *WorkerObservation
	// DecisionPending reports whether the staged worker-finished kick's subject job
	// has an open worker decision request at delivery time.
	DecisionPending bool
	// DirectWorkReturns reports whether direct product writes return once workers and results settle.
	DirectWorkReturns bool
	// PartialWorkers counts workers whose latest report is partial.
	PartialWorkers     int
	PromotedPaths      []string
	AdvanceWhenGateMet string
	FailedLeaves       []string
	GateObligations    []GateObligation
	// Progress fields keep guidance behind the checklist latch.
	ProgressOpenItems    int
	ProgressClosureArmed bool
	// CanResumeWait reports whether an unconsumed interrupted wait lease can be resumed.
	CanResumeWait bool
	// SuppressGroupAction omits the repeated group-level instruction on additional
	// worker-finished notices delivered in the same wake.
	SuppressGroupAction bool
	// splitPartsDelim is an internal host delimiter for one-pass instruction/data splitting.
	splitPartsDelim string
}

// GateObligation is a compact gate-feedback projection for kick templates.
type GateObligation struct {
	ID       string
	Purpose  string
	Satisfy  []string
	Missing  []string
	Required []string
}
