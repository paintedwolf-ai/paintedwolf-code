package evidence

import "strings"

type verbatimShapeVerifier struct{}

func (verbatimShapeVerifier) Verify(rec Record, claim Claim) (bool, string) {
	if strings.TrimSpace(claim.Excerpt) == "" {
		return true, ""
	}
	if rec.Kind == "command" && rec.Fidelity == FidelityOpaque && isProgramObservationTool(rec.SourceTool) {
		rec.Body = programObservationExcerptBodies(rec)
	}
	if excerptInRecordBodies(rec, claim.Excerpt) {
		return true, ""
	}
	return false, ""
}
