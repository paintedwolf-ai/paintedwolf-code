package progress

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

// Keep every other input valid while changing one binding or measurement.
// An adapter that merely ran cannot verify a different assertion or subject.
func checkReceiptScopeAndContradictions(t *testing.T, o VerificationObjective, proof VerificationObservation) {
	t.Helper()
	check := func(name string, want api.VerificationDecision, edit func(*VerificationArtifact, *VerificationObservation)) {
		t.Helper()
		current, evidence := o.Artifact, proof
		edit(&current, &evidence)
		decision := o.Evaluate(current, evidence)
		if decision.Status != want || (want == api.VerificationDecisionFailed && decision.ReceiptID != proof.ReceiptID) {
			t.Errorf("%s %s: got %+v, want %s", o.Predicate.Kind, name, decision, want)
		}
	}
	check("contradictory measurement", api.VerificationDecisionFailed, func(_ *VerificationArtifact, p *VerificationObservation) {
		if o.Predicate.Maximum != 0 {
			p.Count = o.Predicate.Maximum + 1
		} else if o.Predicate.Expected == "pass" {
			p.Observed = "fail"
		} else if o.Predicate.Expected == "0" {
			p.Observed = "1"
		} else {
			p.Observed = "0"
		}
	})
	check("rewritten same path", api.VerificationDecisionUnverified, func(a *VerificationArtifact, _ *VerificationObservation) { a.Version += "-new" })
	check("missing receipt", api.VerificationDecisionUnverified, func(_ *VerificationArtifact, p *VerificationObservation) { p.ReceiptID = "" })
	check("sibling session", api.VerificationDecisionUnverified, func(_ *VerificationArtifact, p *VerificationObservation) { p.Objective.SessionID += "-sibling" })
	check("sibling item", api.VerificationDecisionUnverified, func(_ *VerificationArtifact, p *VerificationObservation) { p.Objective.ItemID = "p2" })
	check("earlier turn", api.VerificationDecisionUnverified, func(_ *VerificationArtifact, p *VerificationObservation) { p.Objective.TurnID += "-old" })
	check("unexecuted", api.VerificationDecisionUnverified, func(_ *VerificationArtifact, p *VerificationObservation) { p.Executed = false })
	check("different assertion", api.VerificationDecisionUnverified, func(_ *VerificationArtifact, p *VerificationObservation) {
		if o.Predicate.Maximum != 0 {
			p.Objective.Predicate.Maximum++
		} else {
			p.Objective.Predicate.Selector += "-other"
		}
	})
	check("skipped", api.VerificationDecisionSkipped, func(_ *VerificationArtifact, p *VerificationObservation) { p.Skipped = true })
}
