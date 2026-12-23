package report

// gapEffect is what an outstanding gap of one kind does to completeness.
type gapEffect uint8

const (
	// gapLeavesIncomplete makes the report incomplete.
	gapLeavesIncomplete gapEffect = iota + 1
	// gapNeedsAssessment makes the report incomplete unless the accepted
	// coverage review assessed every open claim.
	gapNeedsAssessment
	// gapLeavesMostly makes a complete report mostly complete; an accepted
	// coverage review discloses it instead of listing it as not covered.
	gapLeavesMostly
	// gapDisclosedOnly is listed among scanner limits and never lowers completeness.
	gapDisclosedOnly
)

type gapKindSpec struct {
	Kind   string
	Effect gapEffect
}

// gapKinds is the one definition of the host gap kinds. Its order puts the
// gaps that leave work incomplete first; the brief and the not-covered list
// follow it, and completeness reads each kind's effect. A gap kind with no
// entry leaves the report incomplete.
var gapKinds = []gapKindSpec{
	{GapInventoryUnaccounted, gapLeavesIncomplete},
	{GapCoverageUnreviewed, gapLeavesIncomplete},
	{GapClaimsOpen, gapNeedsAssessment},
	{GapLegsUnfinished, gapLeavesIncomplete},
	{GapScansFailed, gapLeavesIncomplete},
	{GapLegsPartial, gapLeavesMostly},
	{GapWorkersPartial, gapLeavesMostly},
	{GapScansMoved, gapLeavesMostly},
	{GapScansStanding, gapDisclosedOnly},
}

func gapEffectOf(kind string) gapEffect {
	for _, spec := range gapKinds {
		if spec.Kind == kind {
			return spec.Effect
		}
	}
	return gapLeavesIncomplete
}
