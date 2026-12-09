package evidence

// GateType names the workflow gate a gate record answers. The strings persist
// as Record.GateType.
type GateType string

const (
	GateTypeVerify           GateType = "verify"
	GateTypeReview           GateType = "review"
	GateTypeTest             GateType = "test"
	GateTypeSecurity         GateType = "security"
	GateTypePlanReview       GateType = "plan_review"
	GateTypePlanReviewAlt    GateType = "plan_review_alt"
	GateTypeSurveyClaims     GateType = "survey_claims"
	GateTypeSurveyChallenged GateType = "survey_challenged"
	GateTypeOptionsJudge     GateType = "options_judge"
)

// GateAnchor is the artifact set a passing record of a gate type must carry.
type GateAnchor string

const (
	// GateAnchorVerdict needs only the passing verdict.
	GateAnchorVerdict GateAnchor = "verdict"
	// GateAnchorCommandRun needs the command and its exit code.
	GateAnchorCommandRun GateAnchor = "command_run"
	// GateAnchorSecurityScan needs a complete scan bound to a source snapshot.
	GateAnchorSecurityScan GateAnchor = "security_scan"
	// GateAnchorCitedEvidence needs non-empty cited evidence.
	GateAnchorCitedEvidence GateAnchor = "cited_evidence"
	// GateAnchorAdvisory never satisfies a dispatch or closeout gate alone.
	GateAnchorAdvisory GateAnchor = "advisory"
)

// gateTypeFacts declares each gate type once: the worker agent that runs it
// (model selection comes from model_policy.agent_pool) and its anchor.
var gateTypeFacts = []struct {
	gate   GateType
	agent  string
	anchor GateAnchor
}{
	{GateTypeVerify, "implementer", GateAnchorCommandRun},
	{GateTypeReview, "code-reviewer", GateAnchorVerdict},
	{GateTypeTest, "implementer", GateAnchorCommandRun},
	{GateTypeSecurity, "security-reviewer", GateAnchorSecurityScan},
	{GateTypePlanReview, "plan-reviewer", GateAnchorAdvisory},
	{GateTypePlanReviewAlt, "plan-reviewer-alt", GateAnchorAdvisory},
	{GateTypeSurveyClaims, "security-reviewer", GateAnchorCitedEvidence},
	{GateTypeSurveyChallenged, "skeptic", GateAnchorCitedEvidence},
	{GateTypeOptionsJudge, "skeptic", GateAnchorCitedEvidence},
}

// AllGateTypes returns every GateType in declaration order.
func AllGateTypes() []GateType {
	out := make([]GateType, 0, len(gateTypeFacts))
	for _, fact := range gateTypeFacts {
		out = append(out, fact.gate)
	}
	return out
}

// Anchor returns the gate type's declared anchor; an unknown type has none.
func (g GateType) Anchor() (GateAnchor, bool) {
	for _, fact := range gateTypeFacts {
		if fact.gate == g {
			return fact.anchor, true
		}
	}
	return "", false
}

// GateVerdict is the outcome a gate record states. The strings persist as
// Record.GateVerdict.
type GateVerdict string

const (
	GateVerdictPassed GateVerdict = "passed"
	GateVerdictFailed GateVerdict = "failed"
	// GateVerdictUnverifiable means the attempt reached no verdict about the
	// work: the boundary stopped the run, or it never produced one. Failed is
	// a result; this is its absence.
	GateVerdictUnverifiable           GateVerdict = "unverifiable"
	GateVerdictApproved               GateVerdict = "approved"
	GateVerdictNeedsChanges           GateVerdict = "needs_changes"
	GateVerdictNeedsChangesOverridden GateVerdict = "needs_changes_overridden"
)

// gateVerdictFacts declares each verdict once: whether it can satisfy a gate
// once the gate's anchors are present.
var gateVerdictFacts = []struct {
	verdict GateVerdict
	passes  bool
}{
	{GateVerdictPassed, true},
	{GateVerdictFailed, false},
	{GateVerdictUnverifiable, false},
	{GateVerdictApproved, true},
	{GateVerdictNeedsChanges, false},
	{GateVerdictNeedsChangesOverridden, false},
}

// AllGateVerdicts returns every GateVerdict in declaration order.
func AllGateVerdicts() []GateVerdict {
	out := make([]GateVerdict, 0, len(gateVerdictFacts))
	for _, fact := range gateVerdictFacts {
		out = append(out, fact.verdict)
	}
	return out
}

// Passes reports whether the verdict can satisfy a gate once its anchors are
// present; an unknown verdict cannot.
func (v GateVerdict) Passes() bool {
	for _, fact := range gateVerdictFacts {
		if fact.verdict == v {
			return fact.passes
		}
	}
	return false
}

// GateRecommendedAgent returns the recommended worker agent id for a gate type.
func GateRecommendedAgent(gate GateType) (string, bool) {
	for _, fact := range gateTypeFacts {
		if fact.gate == gate {
			return fact.agent, true
		}
	}
	return "", false
}

// GateRecommendedAgents returns a copy of the gate type → agent id mapping.
func GateRecommendedAgents() map[GateType]string {
	out := make(map[GateType]string, len(gateTypeFacts))
	for _, fact := range gateTypeFacts {
		out[fact.gate] = fact.agent
	}
	return out
}
