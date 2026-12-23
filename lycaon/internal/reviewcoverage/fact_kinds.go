package reviewcoverage

// Fact kinds the host writes. A gap from a scan warning carries the
// warning's own kind.
const (
	FactPlannedArea    = "planned_area"
	FactReviewState    = "review_state"
	FactScanInventory  = "scan_inventory"
	FactSourceChanged  = "source_changed"
	FactScanFailed     = "scan_failed"
	FactSourceScope    = "source_scope"
	FactWorkerScope    = "worker_scope"
	FactSupportingWork = "supporting_work"
	FactReviewQuestion = "review_question"
)

// factGate is which workflow gate checks a gap of one kind itself.
type factGate uint8

const (
	// gateEveryPhase: the gap has its own gate in every phase.
	gateEveryPhase factGate = iota + 1
	// gateOwnPhase: the gap's own phase has a gate for it.
	gateOwnPhase
)

// factGates declares the gap kinds whose freshness or completion a workflow
// gate checks itself; an assignment's scope leaves them out where that gate
// applies. A kind with no entry stays in every scope.
var factGates = map[string]factGate{
	// Question freshness has its own workflow gate.
	FactReviewQuestion: gateEveryPhase,
	// Reviewer completion has its own workflow gate.
	FactSupportingWork: gateOwnPhase,
	FactWorkerScope:    gateOwnPhase,
}

// gatedElsewhere reports whether a gap leaves an assignment's scope in phase.
func gatedElsewhere(gap Fact, phase string) bool {
	switch factGates[gap.Kind] {
	case gateEveryPhase:
		return true
	case gateOwnPhase:
		return gap.Phase == phase
	}
	return false
}

// IsQuestion reports whether a fact is a review question.
func IsQuestion(f Fact) bool { return f.Kind == FactReviewQuestion }
