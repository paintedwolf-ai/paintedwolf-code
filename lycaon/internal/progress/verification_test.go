package progress

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestVerificationResolvesExactScopedPredicate(t *testing.T) {
	o := VerificationObjective{SessionID: "session", TurnID: "turn", ItemID: "p2", Artifact: VerificationArtifact{Kind: "file", Identity: "report.pdf", Version: "digest-A"}, Predicate: VerificationPredicate{Kind: "page_count", Minimum: 1, Maximum: 2}}
	current := o.Artifact
	proof := VerificationObservation{ReceiptID: "child", Objective: o, Method: "structural_pdf", Executed: true, Count: 2}
	for _, tc := range []struct {
		name   string
		status api.VerificationDecision
		edit   func(*VerificationArtifact, *VerificationObservation)
	}{
		{"measured", "verified", func(*VerificationArtifact, *VerificationObservation) {}},
		{"over limit", "failed", func(_ *VerificationArtifact, p *VerificationObservation) { p.Count = 3 }},
		{"heuristic printed zero but exited successfully", "unverified", func(_ *VerificationArtifact, p *VerificationObservation) {
			p.Method = "child_exit"
			p.Count = 0
			p.Observed = "0"
		}},
		{"zero structural result", "unverified", func(_ *VerificationArtifact, p *VerificationObservation) { p.Count = 0 }},
		{"rewritten same path", "unverified", func(a *VerificationArtifact, _ *VerificationObservation) { a.Version = "digest-B" }},
		{"different session", "unverified", func(_ *VerificationArtifact, p *VerificationObservation) { p.Objective.SessionID = "sibling" }},
		{"different assertion", "unverified", func(_ *VerificationArtifact, p *VerificationObservation) { p.Objective.Predicate.Maximum = 8 }},
		{"skipped", "skipped", func(_ *VerificationArtifact, p *VerificationObservation) { p.Skipped = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, p := current, proof
			tc.edit(&a, &p)
			if d := o.Evaluate(a, p); d.Status != tc.status {
				t.Fatalf("%+v", d)
			}
		})
	}
	o.Artifact = VerificationArtifact{Kind: "deployment", Identity: "game", Version: "deployment-2"}
	o.Predicate = VerificationPredicate{Kind: "transition", Selector: "end-turn", Expected: "won"}
	proof = VerificationObservation{ReceiptID: "action", Objective: o, Method: "browser_transition", Executed: true, Selector: "end-turn", Observed: "won"}
	if d := o.Evaluate(o.Artifact, proof); d.Status != "verified" {
		t.Fatal(d)
	}
	proof.Method = "home_page_capture"
	if d := o.Evaluate(o.Artifact, proof); d.Status != "unverified" {
		t.Fatal(d)
	}
	o.Predicate = VerificationPredicate{Kind: "exit_status", Selector: "reject-invalid", Expected: "1"}
	proof = VerificationObservation{ReceiptID: "child", Objective: o, Method: "child_exit", Executed: true, Selector: "reject-invalid", Observed: "1"}
	if d := o.Evaluate(o.Artifact, proof); d.Status != "verified" {
		t.Fatal(d)
	}
	o.Predicate = VerificationPredicate{Kind: "suite", Selector: "behavior", Expected: "pass"}
	proof = VerificationObservation{ReceiptID: "check", Objective: o, Method: "test_suite", Executed: true, Selector: "behavior", Observed: "pass", Count: 0}
	if d := o.Evaluate(o.Artifact, proof); d.Status != "unverified" {
		t.Fatal(d)
	}
}
