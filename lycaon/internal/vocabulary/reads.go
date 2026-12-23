package vocabulary

import (
	"math/bits"
	"strings"
)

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

// readNames follows the declaration order above.
var readNames = [...]string{
	"blueprint", "evidence", "source_check", "source_snapshot", "plan_progress",
	"delivery_report", "scans", "scanner_settings", "obligation", "workers",
	"child_run", "approvals", "grounding", "repeated_calls",
}

// Each returns the sources in the set, one per element.
func (r Reads) Each() []Reads {
	out := make([]Reads, 0, bits.OnesCount32(uint32(r)))
	for source := Reads(1); source < readsEnd; source <<= 1 {
		if r&source != 0 {
			out = append(out, source)
		}
	}
	return out
}

func (r Reads) String() string {
	names := make([]string, 0, len(readNames))
	for _, source := range r.Each() {
		names = append(names, readNames[bits.TrailingZeros32(uint32(source))])
	}
	return strings.Join(names, ",")
}
