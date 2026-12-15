package guard

import (
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// PublishCloseoutGrounding publishes a verdict's facts for OAR.
func PublishCloseoutGrounding(gc *oar.GuardContext, surfaceID string, draft guidance.CloseoutDraft, verdict CloseoutGroundingVerdict) {
	if gc == nil {
		return
	}
	gc.Session.Surface = strings.TrimSpace(surfaceID)
	if verdict.CitationsRequired {
		gc.Rejection.RejectObservation = toolrejection.RejectObservationCitationsRequired
		putCloseoutRejectData(gc, verdict.HintData,
			policycode.SynthCitationsRequired.String(), policycode.InvestCitationsRequired.String())
		return
	}
	publishCloseoutCitationFacts(gc, verdict)
}

// publishCloseoutCitationFacts publishes citation observations.
func publishCloseoutCitationFacts(gc *oar.GuardContext, verdict CloseoutGroundingVerdict) {
	if gc == nil {
		return
	}
	offenders := append([]string(nil), verdict.Offenders...)
	switch {
	case len(verdict.UnobservedHandles) > 0:
		gc.Grounding.UnobservedCitedHandles = append([]string(nil), verdict.UnobservedHandles...)
		putCloseoutRejectData(gc, verdict.HintData,
			policycode.SynthHandleNotInLegs.String(), policycode.InvestHandleNotObserved.String())
	case len(verdict.UnobservedURLs) > 0:
		gc.Grounding.UnobservedCitedURLs = append([]string(nil), verdict.UnobservedURLs...)
		putCloseoutRejectData(gc, verdict.HintData,
			policycode.SynthUrlNotObserved.String(), policycode.InvestUrlNotObserved.String())
	case verdict.CitationUnverifiable:
		if len(offenders) == 0 {
			return
		}
		gc.Grounding.CitationUnverifiable = true
		putCloseoutRejectData(gc, verdict.HintData,
			policycode.SynthCitationUnverifiable.String(), policycode.InvestCitationUnverifiable.String())
	}
}

func putCloseoutRejectData(gc *oar.GuardContext, hintData map[string]any, codes ...string) {
	for _, code := range codes {
		gc.PutRejectData(code, hintData)
	}
}
