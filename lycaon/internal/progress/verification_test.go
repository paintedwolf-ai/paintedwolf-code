package progress

import "testing"

// Keep every other input valid while changing one binding or measurement.
// An adapter that merely ran cannot verify a different assertion or subject.
func checkReceiptScopeAndContradictions(t *testing.T, o VerificationObjective, proof VerificationObservation) {
	t.Helper()
	check := func(name string, want VerificationStatus, edit func(*VerificationArtifact, *VerificationObservation)) {
		t.Helper()
		current, evidence := o.Artifact, proof
		edit(&current, &evidence)
		decision := o.Evaluate(current, evidence)
		if decision.Status != want || (want == VerificationFailed && decision.ReceiptID != proof.ReceiptID) {
			t.Errorf("%s %s: got %+v, want %s", o.Predicate.Kind, name, decision, want)
		}
	}
	check("contradictory measurement", VerificationFailed, func(_ *VerificationArtifact, p *VerificationObservation) {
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
	check("rewritten same path", VerificationUnverified, func(a *VerificationArtifact, _ *VerificationObservation) { a.Version += "-new" })
	check("missing receipt", VerificationUnverified, func(_ *VerificationArtifact, p *VerificationObservation) { p.ReceiptID = "" })
	check("sibling session", VerificationUnverified, func(_ *VerificationArtifact, p *VerificationObservation) { p.Objective.SessionID += "-sibling" })
	check("sibling item", VerificationUnverified, func(_ *VerificationArtifact, p *VerificationObservation) { p.Objective.ItemID = "p2" })
	check("earlier turn", VerificationUnverified, func(_ *VerificationArtifact, p *VerificationObservation) { p.Objective.TurnID += "-old" })
	check("unexecuted", VerificationUnverified, func(_ *VerificationArtifact, p *VerificationObservation) { p.Executed = false })
	check("different assertion", VerificationUnverified, func(_ *VerificationArtifact, p *VerificationObservation) {
		if o.Predicate.Maximum != 0 {
			p.Objective.Predicate.Maximum++
		} else {
			p.Objective.Predicate.Selector += "-other"
		}
	})
	check("skipped", VerificationSkipped, func(_ *VerificationArtifact, p *VerificationObservation) { p.Skipped = true })
}
