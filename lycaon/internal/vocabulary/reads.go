package vocabulary

// Reads is a set of host sources a condition consults. Every evaluation also
// has the workflow run with its variables and the run's session; those are not
// listed.
type Reads uint32

const (
	// ReadsBlueprint is the run's plan or blueprint file.
	ReadsBlueprint Reads = 1 << iota
	// ReadsEvidence is the evidence files checks and scans leave behind.
	ReadsEvidence
	// ReadsSourceCheck is whether the session's source passed its checks.
	ReadsSourceCheck
	// ReadsSourceSnapshot is the identity of the project's current source.
	ReadsSourceSnapshot
	// ReadsPlanProgress is the session's plan steps and their closeout.
	ReadsPlanProgress
	// ReadsDeliveryReport is whether the phase has delivered its report.
	ReadsDeliveryReport
	// ReadsScans is the session's code scans.
	ReadsScans
	// ReadsScannerSettings is whether security scanners are on.
	ReadsScannerSettings
	// ReadsObligation is the phase's obligation and what settles it.
	ReadsObligation
	// ReadsWorkers is the session's worker jobs.
	ReadsWorkers
	// ReadsChildRun is the run's child workflow run.
	ReadsChildRun
	// ReadsApprovals is the session's approval answers.
	ReadsApprovals
	// ReadsGrounding is the session's grounding state.
	ReadsGrounding
	// ReadsRepeatedCalls is the session's count of repeated calls.
	ReadsRepeatedCalls
	readsEnd
)

// AllReads holds every declared source.
const AllReads = readsEnd - 1
