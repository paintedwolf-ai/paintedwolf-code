package grounding

import (
	"strings"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
)

// ObserveVerdict records a typed grounding verdict on the OAR guard context.
func ObserveVerdict(gc *oar.GuardContext, verdict GroundingVerdict) {
	if gc == nil || verdict.OK || verdict.Code == "" {
		return
	}
	code := strings.TrimSpace(verdict.Code)
	data := map[string]any{"grounding_verdict": code, "grounding_reason": verdict.Reason}
	if verdict.LegID != "" {
		data["leg_id"] = verdict.LegID
	}
	switch code {
	case policycode.CoordinatorGroundingEscalated.String():
		gc.Grounding.GroundingEscalated = true
		gc.Grounding.ClaimsCompletion = true
	case policycode.AmbientGroundingEscalated.String():
		gc.Grounding.GroundingEscalated = true
		gc.Grounding.ClaimsCompletion = false
	case policycode.CoordinatorUngroundedClaim.String():
		gc.Grounding.ClaimsCompletion = true
		gc.Grounding.HasMatchingLedgerJob = false
	case policycode.CoordinatorCriteriaUnmet.String():
		gc.Grounding.ClaimsCompletion = true
		gc.Grounding.HasMatchingLedgerJob = true
	case policycode.AmbientUngroundedCompletion.String():
		gc.Grounding.LastAuditUngrounded = true
		gc.Grounding.HasMatchingLedgerJob = false
		gc.Grounding.ClaimsCompletion = false
	default:
		// An ambient audit records failure without identifying offending citations.
		gc.Grounding.LastAuditUngrounded = true
		gc.Grounding.ClaimsCompletion = false
		annotateAmbientAuditSurface(gc, code)
	}
	gc.PutRejectData(code, data)
}

func annotateAmbientAuditSurface(gc *oar.GuardContext, code string) {
	switch code {
	case policycode.InvestHandleNotObserved.String(), policycode.InvestUrlNotObserved.String(),
		policycode.InvestCitationUnverifiable.String(), policycode.InvestCitationsRequired.String():
		gc.Session.Surface = "implement_investigate"
	case policycode.SynthHandleNotInLegs.String(), policycode.SynthUrlNotObserved.String(),
		policycode.SynthCitationUnverifiable.String(), policycode.SynthCitationsRequired.String():
		if gc.Session.Surface == "" {
			gc.Session.Surface = "implement_dispatch"
		}
	}
}
